package pkg

import (
	"compress/gzip"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

const (
	streamingBodyCopyBufSize = 64 * 1024
	// streamingCompressThresholdBytes is the uncompressed size above which
	// Content-Encoding (gzip/br) replay switches from in-memory compression
	// to streaming compression via io.Pipe so large BodyRef and multipart
	// assets stay O(128 KiB) RAM while small legacy cases keep exact Content-Length.
	streamingCompressThresholdBytes int64 = 512 << 10
)

// countingWriter counts bytes written to it without retaining them.
type countingWriter int64

func (c *countingWriter) Write(p []byte) (int, error) {
	*c += countingWriter(len(p))
	return len(p), nil
}

// lazyFileBody streams a recording BodyRef file directly from disk on Read,
// validating containment and regular-file status eagerly before returning.
// Because the OS file descriptor is opened lazily on first Read, callers that
// prepare an *http.Request without executing it leak zero file descriptors.
type lazyFileBody struct {
	keployPath string
	relPath    string

	mu     sync.Mutex
	file   *os.File
	closed bool
}

func newLazyFileBody(keployPath, relPath string, expectedSize int64) (*lazyFileBody, int64, error) {
	f, err := OpenRecordingFile(keployPath, relPath)
	if err != nil {
		return nil, 0, err
	}
	st, statErr := f.Stat()
	_ = f.Close()
	if statErr != nil {
		return nil, 0, statErr
	}
	if !st.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("read %s: is not a regular file", relPath)
	}
	if expectedSize > 0 && st.Size() != expectedSize {
		return nil, 0, fmt.Errorf("read %s: size mismatch (file has %d bytes, test case expects %d bytes)", relPath, st.Size(), expectedSize)
	}
	return &lazyFileBody{keployPath: keployPath, relPath: relPath}, st.Size(), nil
}

func (b *lazyFileBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	f := b.file
	if f == nil {
		var err error
		f, err = OpenRecordingFile(b.keployPath, b.relPath)
		if err != nil {
			b.mu.Unlock()
			return 0, err
		}
		b.file = f
	}
	b.mu.Unlock()
	return f.Read(p)
}

func (b *lazyFileBody) Close() error {
	b.mu.Lock()
	b.closed = true
	f := b.file
	b.file = nil
	b.mu.Unlock()
	if f != nil {
		return f.Close()
	}
	return nil
}

type multipartPartPlan struct {
	key      string
	isFile   bool
	filePath string
	fileName string
	value    string
}

// lazyMultipartBody streams a multipart/form-data request body via io.Pipe and
// a 64 KiB copy buffer so multi-hundred-MiB file uploads replay with O(128 KiB)
// RAM instead of buffering the entire request body in bytes.Buffer.
type lazyMultipartBody struct {
	keployPath string
	boundary   string
	parts      []multipartPartPlan
	logger     *zap.Logger

	mu     sync.Mutex
	pr     *io.PipeReader
	done   chan struct{}
	closed bool
}

// buildStreamingMultipartPlan eagerly validates every file part in form (via
// OpenRecordingFile + Stat, preserving exact models.FormFileError semantics
// before any HTTP connection is opened) and computes the exact wire
// Content-Length and boundary without reading any file contents into RAM.
func buildStreamingMultipartPlan(keployPath string, form []models.FormData, logger *zap.Logger) (*lazyMultipartBody, string, int64, error) {
	var cw countingWriter
	mw := multipart.NewWriter(&cw)
	boundary := mw.Boundary()
	contentType := mw.FormDataContentType()

	plans := make([]multipartPartPlan, 0, len(form))
	for _, field := range form {
		logger.Debug("multipart field",
			zap.String("key", field.Key),
			zap.Int("values", len(field.Values)),
			zap.Int("paths", len(field.Paths)),
		)
		for _, path := range field.Paths {
			logger.Debug("multipart file path", zap.String("path", models.FormFilePathLogText(path)), zap.String("field", field.Key))
			file, ferr := OpenRecordingFile(keployPath, path)
			if ferr != nil {
				ferr := models.FormFileError{Err: ferr, Paths: []string{path}}
				utils.LogError(logger, models.FormFilePathsInError(ferr.Err, path), "failed to open the multipart file kept beside the test case", zap.String("field", field.Key))
				return nil, "", 0, ferr
			}
			st, serr := file.Stat()
			fileNameOnDisk := file.Name()
			cerr := file.Close()
			if serr != nil {
				serr := models.FormFileError{Err: serr, Paths: []string{path, fileNameOnDisk}}
				utils.LogError(logger, models.FormFilePathsInError(serr.Err, serr.Paths...), "failed to write multipart file part", zap.String("field", field.Key), zap.String("path", models.FormFilePathLogText(path)))
				return nil, "", 0, serr
			}
			if st.IsDir() {
				derr := models.FormFileError{Err: fmt.Errorf("read %s: is a directory", fileNameOnDisk), Paths: []string{path, fileNameOnDisk}}
				utils.LogError(logger, models.FormFilePathsInError(derr.Err, derr.Paths...), "failed to write multipart file part", zap.String("field", field.Key), zap.String("path", models.FormFilePathLogText(path)))
				return nil, "", 0, derr
			}
			if !st.Mode().IsRegular() {
				rerr := models.FormFileError{Err: fmt.Errorf("read %s: is not a regular file", fileNameOnDisk), Paths: []string{path, fileNameOnDisk}}
				utils.LogError(logger, models.FormFilePathsInError(rerr.Err, rerr.Paths...), "failed to write multipart file part", zap.String("field", field.Key), zap.String("path", models.FormFilePathLogText(path)))
				return nil, "", 0, rerr
			}
			if cerr != nil {
				cerr := models.FormFileError{Err: cerr, Paths: []string{path}}
				utils.LogError(logger, models.FormFilePathsInError(cerr.Err, path), "failed to close multipart file", zap.String("path", models.FormFilePathLogText(path)))
				return nil, "", 0, cerr
			}
			base := filepath.Base(path)
			if _, perr := mw.CreateFormFile(field.Key, base); perr != nil {
				utils.LogError(logger, perr, "failed to create multipart file part", zap.String("field", field.Key))
				return nil, "", 0, perr
			}
			cw += countingWriter(st.Size())
			plans = append(plans, multipartPartPlan{
				key:      field.Key,
				isFile:   true,
				filePath: path,
				fileName: base,
			})
		}
		for valueIndex, value := range field.Values {
			logger.Debug("multipart field value",
				zap.String("field", field.Key),
				zap.Int("value_len", len(value)),
				zap.Bool("looks_binary", looksBinary(value)),
			)
			isFileValue := false
			fileName := ""
			if len(field.Paths) == 0 && len(field.FileNames) > 0 {
				isFileValue = true
			} else if len(field.Paths) == 0 && len(field.FileNames) == 0 && looksBinary(value) {
				isFileValue = true
			}
			if isFileValue {
				if len(field.FileNames) > 0 && valueIndex < len(field.FileNames) {
					fileName = field.FileNames[valueIndex]
				}
				if fileName == "" {
					fileName = "upload.bin"
				}
				fileName = filepath.Base(fileName)
				if fileName == "." || fileName == string(filepath.Separator) || fileName == "" {
					fileName = "upload.bin"
				}
				part, perr := mw.CreateFormFile(field.Key, fileName)
				if perr != nil {
					utils.LogError(logger, perr, "failed to create multipart file part", zap.String("field", field.Key))
					return nil, "", 0, perr
				}
				if _, werr := part.Write([]byte(value)); werr != nil {
					utils.LogError(logger, werr, "failed to write multipart file content", zap.String("field", field.Key))
					return nil, "", 0, werr
				}
				plans = append(plans, multipartPartPlan{
					key:      field.Key,
					isFile:   true,
					fileName: fileName,
					value:    value,
				})
				continue
			}
			if werr := mw.WriteField(field.Key, value); werr != nil {
				utils.LogError(logger, werr, "failed to write multipart field", zap.String("field", field.Key))
				return nil, "", 0, werr
			}
			plans = append(plans, multipartPartPlan{
				key:   field.Key,
				value: value,
			})
		}
	}
	if cerr := mw.Close(); cerr != nil {
		utils.LogError(logger, cerr, "failed to close multipart writer")
		return nil, "", 0, cerr
	}
	body := &lazyMultipartBody{
		keployPath: keployPath,
		boundary:   boundary,
		parts:      plans,
		logger:     logger,
	}
	return body, contentType, int64(cw), nil
}

func (b *lazyMultipartBody) clone() *lazyMultipartBody {
	return &lazyMultipartBody{
		keployPath: b.keployPath,
		boundary:   b.boundary,
		parts:      b.parts,
		logger:     b.logger,
	}
}

func (b *lazyMultipartBody) startLocked() *io.PipeReader {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	b.pr = pr
	b.done = done
	go func() {
		defer close(done)
		mw := multipart.NewWriter(pw)
		if err := mw.SetBoundary(b.boundary); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		buf := make([]byte, streamingBodyCopyBufSize)
		for _, p := range b.parts {
			if p.filePath != "" {
				f, err := OpenRecordingFile(b.keployPath, p.filePath)
				if err != nil {
					_ = pw.CloseWithError(models.FormFileError{Err: err, Paths: []string{p.filePath}})
					return
				}
				part, err := mw.CreateFormFile(p.key, p.fileName)
				if err != nil {
					_ = f.Close()
					_ = pw.CloseWithError(err)
					return
				}
				if _, err := io.CopyBuffer(part, f, buf); err != nil {
					fname := f.Name()
					_ = f.Close()
					_ = pw.CloseWithError(models.FormFileError{Err: err, Paths: []string{p.filePath, fname}})
					return
				}
				if err := f.Close(); err != nil {
					_ = pw.CloseWithError(models.FormFileError{Err: err, Paths: []string{p.filePath}})
					return
				}
				continue
			}
			if p.isFile {
				part, err := mw.CreateFormFile(p.key, p.fileName)
				if err != nil {
					_ = pw.CloseWithError(err)
					return
				}
				if _, err := part.Write([]byte(p.value)); err != nil {
					_ = pw.CloseWithError(err)
					return
				}
				continue
			}
			if err := mw.WriteField(p.key, p.value); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		if err := mw.Close(); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()
	return pr
}

func (b *lazyMultipartBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	pr := b.pr
	if pr == nil {
		pr = b.startLocked()
	}
	b.mu.Unlock()
	return pr.Read(p)
}

func (b *lazyMultipartBody) Close() error {
	b.mu.Lock()
	b.closed = true
	pr := b.pr
	done := b.done
	b.mu.Unlock()
	var err error
	if pr != nil {
		err = pr.Close()
	}
	if done != nil {
		<-done
	}
	return err
}

func isStreamableContentEncoding(encoding string) bool {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "gzip", "br":
		return true
	default:
		return false
	}
}

// lazyCompressedBody streams bytes from openSrc through a streaming gzip or
// brotli compressor into an io.Pipe with O(128 KiB) RAM.
type lazyCompressedBody struct {
	encoding string
	openSrc  func() (io.ReadCloser, error)

	mu     sync.Mutex
	pr     *io.PipeReader
	done   chan struct{}
	closed bool
}

func newLazyCompressedBody(encoding string, openSrc func() (io.ReadCloser, error)) *lazyCompressedBody {
	return &lazyCompressedBody{
		encoding: strings.ToLower(strings.TrimSpace(encoding)),
		openSrc:  openSrc,
	}
}

func (b *lazyCompressedBody) clone() *lazyCompressedBody {
	return &lazyCompressedBody{
		encoding: b.encoding,
		openSrc:  b.openSrc,
	}
}

func (b *lazyCompressedBody) startLocked() *io.PipeReader {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	b.pr = pr
	b.done = done
	go func() {
		defer close(done)
		src, err := b.openSrc()
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		defer func() { _ = src.Close() }()

		var cw io.WriteCloser
		switch b.encoding {
		case "gzip":
			cw = gzip.NewWriter(pw)
		case "br":
			cw = brotli.NewWriter(pw)
		default:
			_, cpErr := io.CopyBuffer(pw, src, make([]byte, streamingBodyCopyBufSize))
			_ = pw.CloseWithError(cpErr)
			return
		}

		if _, err := io.CopyBuffer(cw, src, make([]byte, streamingBodyCopyBufSize)); err != nil {
			_ = cw.Close()
			_ = pw.CloseWithError(err)
			return
		}
		if err := cw.Close(); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()
	return pr
}

func (b *lazyCompressedBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	pr := b.pr
	if pr == nil {
		pr = b.startLocked()
	}
	b.mu.Unlock()
	return pr.Read(p)
}

func (b *lazyCompressedBody) Close() error {
	b.mu.Lock()
	b.closed = true
	pr := b.pr
	done := b.done
	b.mu.Unlock()
	var err error
	if pr != nil {
		err = pr.Close()
	}
	if done != nil {
		<-done
	}
	return err
}
