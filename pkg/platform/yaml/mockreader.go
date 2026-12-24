package yaml

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode"

	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

const (
	// mockReaderBufSize is the bufio.Reader buffer size used by MockReader.
	// 256 KiB amortizes read(2) syscalls across large mock files while keeping
	// per-reader memory small.
	mockReaderBufSize = 256 << 10

	// mockReaderMaxKeepBuf bounds the reusable document buffer retained across
	// reads on a MockReader: a rare multi-MiB document is released after it is
	// returned instead of pinning that capacity for the rest of the file.
	mockReaderMaxKeepBuf = 1 << 20
)

// MockReader provides line-by-line reading with "---" as the document delimiter.
// It reads line by line and accumulates until delimiter for memory-efficient streaming.
// For JSON format, it reads NDJSON (one JSON object per line).
type MockReader struct {
	file    *os.File
	reader  *bufio.Reader
	ctx     context.Context
	logger  *zap.Logger
	path    string
	lineNum int
	done    bool
	format  Format
	// docBuf is the reusable buffer that accumulates one document's raw bytes.
	// Reused across ReadNextDocumentBorrowed calls unless cap exceeds
	// mockReaderMaxKeepBuf.
	docBuf []byte
	// unterminated is whether the document last read ended at the end of
	// the file part-way through a line (see Unterminated).
	unterminated bool
	// pos is how many of the file's bytes have been read; docStart, where
	// the document last read starts (see DocOffset).
	pos      int64
	docStart int64
	// pinned is the file as Pin found it: the reader reads none of the
	// file's bytes past its length then, and Stat says it.
	pinned os.FileInfo
}

// NewMockReader creates a reader that accumulates lines until "---" delimiter.
func NewMockReader(ctx context.Context, logger *zap.Logger, path, name string) (*MockReader, error) {
	return NewMockReaderF(ctx, logger, path, name, FormatYAML)
}

func NewMockReaderF(ctx context.Context, logger *zap.Logger, path, name string, format Format) (*MockReader, error) {
	filePath := filepath.Join(path, name+"."+format.FileExtension())
	file, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open mock file: %w", err)
	}
	return newMockReader(ctx, logger, file, filePath, format), nil
}

// newMockReader reads the mock file file, opened at filePath.
func newMockReader(ctx context.Context, logger *zap.Logger, file *os.File, filePath string, format Format) *MockReader {
	return &MockReader{
		file:    file,
		reader:  bufio.NewReaderSize(file, mockReaderBufSize),
		ctx:     ctx,
		logger:  logger,
		path:    filePath,
		lineNum: 0,
		done:    false,
		format:  format,
	}
}

// NewMockReaderAny opens a mock file, preferring `preferred`'s extension but
// falling back to the other format if only that variant exists on disk. The
// returned reader is configured to decode the actual file's format, so
// callers that have mocks still recorded as YAML keep working even when
// StorageFormat is set to json (and vice versa).
func NewMockReaderAny(ctx context.Context, logger *zap.Logger, path, name string, preferred Format) (*MockReader, error) {
	other := preferred
	if preferred == FormatJSON {
		other = FormatYAML
	} else {
		other = FormatJSON
	}
	for _, f := range [2]Format{preferred, other} {
		filePath := filepath.Join(path, name+"."+f.FileExtension())
		if _, statErr := os.Stat(filePath); statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			return nil, statErr
		}
		return NewMockReaderF(ctx, logger, path, name, f)
	}
	return nil, fmt.Errorf("failed to open mock file: %w", os.ErrNotExist)
}

// ReadNextDocument reads lines until it encounters "---" or EOF (YAML),
// or reads one line for NDJSON (JSON format). The returned slice is owned by
// the caller and remains valid across subsequent reads.
func (r *MockReader) ReadNextDocument() ([]byte, error) {
	doc, err := r.ReadNextDocumentBorrowed()
	if err != nil {
		return nil, err
	}
	return bytes.Clone(doc), nil
}

// ReadNextDocumentBorrowed reads lines until it encounters "---" or EOF (YAML),
// or reads one line for NDJSON (JSON format), returning a slice backed by the
// reader's reusable buffer. The returned bytes are valid only until the next
// read call on r (or Close). DocOffset and byte counts always reflect raw
// UTF-8 byte positions in the file.
func (r *MockReader) ReadNextDocumentBorrowed() ([]byte, error) {
	r.unterminated = false
	if r.done {
		return nil, io.EOF
	}

	if r.format == FormatJSON {
		return r.readNextJSONLineBorrowed()
	}
	return r.readNextYAMLDocumentBorrowed()
}

func (r *MockReader) resetDocBuf() {
	if cap(r.docBuf) > mockReaderMaxKeepBuf {
		r.docBuf = nil
	} else {
		r.docBuf = r.docBuf[:0]
	}
}

func (r *MockReader) readNextJSONLineBorrowed() ([]byte, error) {
	r.resetDocBuf()
	for {
		select {
		case <-r.ctx.Done():
			return nil, r.ctx.Err()
		default:
		}

		lineStart := r.pos
		frag, err := r.reader.ReadSlice('\n')
		var line []byte
		if err == bufio.ErrBufferFull {
			r.docBuf = append(r.docBuf[:0], frag...)
			for err == bufio.ErrBufferFull {
				frag, err = r.reader.ReadSlice('\n')
				r.docBuf = append(r.docBuf, frag...)
			}
			line = r.docBuf
		} else {
			line = frag
		}
		r.lineNum++
		r.pos += int64(len(line))

		if err != nil {
			if err == io.EOF {
				r.done = true
				trimmed, lead := trimSpaceBytesWithLead(line)
				if len(trimmed) > 0 {
					r.unterminated = true
					r.docStart = lineStart + lead
					return trimmed, nil
				}
				return nil, io.EOF
			}
			return nil, fmt.Errorf("failed to read line %d: %w", r.lineNum, err)
		}

		trimmed, lead := trimSpaceBytesWithLead(line)
		if len(trimmed) == 0 {
			continue // skip empty lines
		}
		r.docStart = lineStart + lead
		return trimmed, nil
	}
}

func (r *MockReader) readNextYAMLDocumentBorrowed() ([]byte, error) {
	r.resetDocBuf()
	isFirstDoc := r.lineNum == 0

	for {
		select {
		case <-r.ctx.Done():
			return nil, r.ctx.Err()
		default:
		}

		// At io.EOF, frag is the file's last line when the file does not end
		// with a newline (and empty when it does). That line is still part of
		// the document, so it is handled like any other before EOF ends it.
		lineStart := r.pos
		docLenBefore := len(r.docBuf)
		frag, err := r.reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			r.docBuf = append(r.docBuf, frag...)
			for err == bufio.ErrBufferFull {
				frag, err = r.reader.ReadSlice('\n')
				r.docBuf = append(r.docBuf, frag...)
			}
			line := r.docBuf[docLenBefore:]
			r.lineNum++
			r.pos += int64(len(line))
			if err != nil && err != io.EOF {
				return nil, fmt.Errorf("failed to read line %d: %w", r.lineNum, err)
			}
			atEOF := err == io.EOF

			if isDocumentMarkerBytes(line) {
				r.docBuf = r.docBuf[:docLenBefore]
				if len(r.docBuf) == 0 {
					continue
				}
				return r.docBuf, nil
			}
			if isFirstDoc && docLenBefore == 0 && startsWithHashAfterSpace(line) {
				r.docBuf = r.docBuf[:0]
			} else {
				if docLenBefore == 0 {
					r.docStart = lineStart
				}
				r.unterminated = atEOF && len(line) != 0
			}
			if atEOF {
				r.done = true
				if len(r.docBuf) > 0 {
					return r.docBuf, nil
				}
				return nil, io.EOF
			}
			continue
		}

		r.lineNum++
		r.pos += int64(len(frag))
		if err != nil && err != io.EOF {
			return nil, fmt.Errorf("failed to read line %d: %w", r.lineNum, err)
		}
		atEOF := err == io.EOF

		if isDocumentMarkerBytes(frag) {
			if len(r.docBuf) == 0 {
				continue
			}
			return r.docBuf, nil
		}

		if !isFirstDoc || len(r.docBuf) != 0 || !startsWithHashAfterSpace(frag) {
			if len(r.docBuf) == 0 {
				r.docStart = lineStart
			}
			r.docBuf = append(r.docBuf, frag...)
			r.unterminated = atEOF && len(frag) != 0
		}

		if atEOF {
			r.done = true
			if len(r.docBuf) > 0 {
				return r.docBuf, nil
			}
			return nil, io.EOF
		}
	}
}

// trimSpaceBytesWithLead trims leading and trailing Unicode whitespace from
// line and returns both the trimmed subslice and the number of leading UTF-8
// bytes removed.
func trimSpaceBytesWithLead(line []byte) ([]byte, int64) {
	start := 0
	for start < len(line) {
		c := line[start]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\v' || c == '\f' {
			start++
			continue
		}
		if c >= 0x80 {
			left := bytes.TrimLeftFunc(line[start:], unicode.IsSpace)
			lead := int64(len(line) - len(left))
			return bytes.TrimRightFunc(left, unicode.IsSpace), lead
		}
		break
	}
	end := len(line)
	for end > start {
		c := line[end-1]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\v' || c == '\f' {
			end--
			continue
		}
		if c >= 0x80 {
			return bytes.TrimRightFunc(line[start:end], unicode.IsSpace), int64(start)
		}
		break
	}
	return line[start:end], int64(start)
}

// startsWithHashAfterSpace reports whether line begins with '#' after any
// leading Unicode whitespace.
func startsWithHashAfterSpace(line []byte) bool {
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\v' || c == '\f' {
			continue
		}
		if c < 0x80 {
			return c == '#'
		}
		left := bytes.TrimLeftFunc(line[i:], unicode.IsSpace)
		return len(left) > 0 && left[0] == '#'
	}
	return false
}

// isDocumentMarkerBytes reports whether line (with its line break, if it has
// one) is a YAML document marker: "---" at column 0, followed only by spaces,
// tabs or the line break.
func isDocumentMarkerBytes(line []byte) bool {
	if len(line) < 3 || line[0] != '-' || line[1] != '-' || line[2] != '-' {
		return false
	}
	for _, b := range line[3:] {
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return false
		}
	}
	return true
}

// Format returns the format the reader is decoding. Callers can use this to
// pick between ReadNextDoc (NetworkTrafficDoc with yaml.Node spec) and
// ReadNextDocJSON (NetworkTrafficDocJSON with json.RawMessage spec) and thus
// skip the yaml.Node bridge on the JSON read path.
func (r *MockReader) Format() Format {
	return r.format
}

// ReadNextDoc reads and decodes the next document.
//
// For JSON files this still goes through the yaml.Node bridge (via
// UnmarshalDoc -> jsonDocToYamlDoc) so callers that rely on
// NetworkTrafficDoc.Spec.Decode(&concreteSpec) keep working. Hot paths that
// want to stay yaml-free on JSON files should use ReadNextDocJSON instead.
func (r *MockReader) ReadNextDoc() (*NetworkTrafficDoc, error) {
	doc, _, err := r.ReadNextDocBytes()
	return doc, err
}

// ReadNextDocBytes is ReadNextDoc that also returns the document's bytes as
// they were read (a YAML document without its "---" separator, or one NDJSON
// line without its newline), for a caller that has to write a document back
// unchanged. The last YAML document of a file that does not end with a
// newline ends without one. A document that does not parse is returned as
// read, with the error.
func (r *MockReader) ReadNextDocBytes() (*NetworkTrafficDoc, []byte, error) {
	data, err := r.ReadNextDocument()
	if err != nil {
		return nil, nil, err
	}

	if len(bytes.TrimSpace(data)) == 0 {
		return r.ReadNextDocBytes()
	}

	if r.format == FormatJSON {
		doc, err := UnmarshalDoc(FormatJSON, data)
		if err != nil {
			return nil, data, fmt.Errorf("failed to decode JSON at line %d: %w", r.lineNum, err)
		}
		return doc, data, nil
	}

	var doc NetworkTrafficDoc
	if err := yamlLib.Unmarshal(data, &doc); err != nil {
		return nil, data, fmt.Errorf("failed to decode YAML at line %d: %w", r.lineNum, err)
	}

	return &doc, data, nil
}

// ReadNextDocJSON reads the next NDJSON line and returns it as a
// NetworkTrafficDocJSON with the spec kept as a json.RawMessage. Only valid
// when the reader's format is JSON; panics (via error) otherwise.
//
// This is the read-side companion to EncodeMockJSON: the entire round-trip
// for a JSON mocks file can now stay on encoding/json with no yaml.Node
// allocation or gopkg.in/yaml.v3 emit/parse.
func (r *MockReader) ReadNextDocJSON() (*NetworkTrafficDocJSON, error) {
	doc, _, err := r.ReadNextDocJSONBytes()
	return doc, err
}

// ReadNextDocJSONBytes is ReadNextDocJSON that also returns the line as it
// was read, without its newline, also when it does not parse (see
// ReadNextDocBytes).
func (r *MockReader) ReadNextDocJSONBytes() (*NetworkTrafficDocJSON, []byte, error) {
	if r.format != FormatJSON {
		return nil, nil, fmt.Errorf("mockreader: ReadNextDocJSON called on %s reader", r.format)
	}
	data, err := r.ReadNextDocument()
	if err != nil {
		return nil, nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return r.ReadNextDocJSONBytes()
	}
	var doc NetworkTrafficDocJSON
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, data, fmt.Errorf("failed to decode JSON at line %d: %w", r.lineNum, err)
	}
	return &doc, data, nil
}

// Unterminated reports whether the document last read is the file's last and
// its last line has no newline: the file ends part-way through a line, as a
// write that was interrupted (the recorder killed, the disk full) leaves it, or
// was saved without a final newline. Such a document may be incomplete.
func (r *MockReader) Unterminated() bool {
	return r.unterminated
}

// AtEOF reports whether the reader reached EOF while reading the document last
// returned. For YAML documents this is true for the final document in the file
// (whether or not it ends with a newline), and false for every document closed
// by a "---" separator. For NDJSON it is true when the last line had no
// trailing newline (and false for a newline-terminated last line until the
// next ReadNextDocument call returns io.EOF).
func (r *MockReader) AtEOF() bool {
	return r.done
}

// LineNum returns the 1-based line number reached so far in the file.
func (r *MockReader) LineNum() int {
	return r.lineNum
}

// DocOffset is where, in the file, the document last read starts: the bytes
// ReadNextDocument (or ReadNextDocBytes, ReadNextDocJSONBytes) returned for it
// are the file's bytes from there on. A read of the document again takes them
// from there, without reading the file up to it.
func (r *MockReader) DocOffset() int64 {
	return r.docStart
}

// Stat is the file the reader reads, as os.SameFile tells it from a file put
// in its place since; for a pinned reader, as it was when it was pinned (Pin).
func (r *MockReader) Stat() (os.FileInfo, error) {
	if r.pinned != nil {
		return r.pinned, nil
	}
	return r.file.Stat()
}

// Pin has the reader read the file only up to its length now, or, given at
// (what an earlier Pin of the same file returned), up to its length then.
// Called before the first read. A mock file is only ever appended to between
// the rewrites that replace it, each append a whole document under the file's
// lock, so a reader pinned while that lock is held against appends reads a
// whole file that no append changes, however long its read takes and however
// much is appended meanwhile: the read no longer needs the lock. A file put in
// place of the one at was taken of, or one shorter than it was, is refused.
func (r *MockReader) Pin(at os.FileInfo) (os.FileInfo, error) {
	if r.pos != 0 || r.done {
		return nil, errors.New("a mock reader is pinned before it reads")
	}
	info, err := r.file.Stat()
	if err != nil {
		return nil, err
	}
	if at != nil {
		if !os.SameFile(info, at) || info.Size() < at.Size() {
			return nil, fmt.Errorf("the mock file %s was replaced or cut since it was first read", r.path)
		}
		info = at
	}
	r.pinned = info
	r.reader = bufio.NewReaderSize(io.LimitReader(r.file, info.Size()), mockReaderBufSize)
	return info, nil
}

// Path returns the path of the file the reader reads.
func (r *MockReader) Path() string {
	return r.path
}

// Close closes the file.
func (r *MockReader) Close() error {
	if r.file != nil {
		return r.file.Close()
	}
	return nil
}
