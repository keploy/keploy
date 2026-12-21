package reportdb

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
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/safeyaml"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

const (
	// DefaultMaxItemBytes caps a single streamed test item's estimated AST/raw
	// footprint in memory (128 MiB, including per-node overhead for YAML).
	DefaultMaxItemBytes int64 = 128 << 20

	// EnvReportMaxItemBytes overrides TestReport.MaxItemBytes and
	// DefaultMaxItemBytes when set to a positive integer number of bytes.
	EnvReportMaxItemBytes = "KEPLOY_REPORT_MAX_ITEM_BYTES"

	// boundedFallbackBytes caps the legacy whole-file fallback used when a
	// single test item exceeds DefaultMaxItemBytes on a file <= 512 MiB.
	boundedFallbackBytes int64 = 512 << 20

	// readBufferSize is the streaming bufio buffer size.
	readBufferSize = 64 << 10
)

var (
	// ErrStopIteration may be returned from a StreamReport callback to stop
	// streaming early without reporting an error.
	ErrStopIteration = errors.New("stop report iteration")

	// ErrItemTooLarge is returned when a single streamed test item exceeds the
	// per-item size bound.
	ErrItemTooLarge = errors.New("report test item exceeds per-item size limit")
)

type streamMeta struct {
	hasTests     bool
	nonNilEmpty  bool
	stoppedEarly bool
}

func (fe *TestReport) effectiveMaxItemBytes() int64 {
	if raw := strings.TrimSpace(os.Getenv(EnvReportMaxItemBytes)); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err == nil && n > 0 {
			return n
		}
		if fe.Logger != nil {
			fe.Logger.Warn("ignoring invalid KEPLOY_REPORT_MAX_ITEM_BYTES value", zap.String("value", raw))
		}
	}
	if fe.MaxItemBytes > 0 {
		return fe.MaxItemBytes
	}
	return DefaultMaxItemBytes
}

// StreamReport streams a test-set report from disk, invoking onTest once per
// TestResult in O(1) memory with no 512 MiB whole-file size cap. The returned
// TestReport holds all header fields with Tests left nil.
func (fe *TestReport) StreamReport(ctx context.Context, testRunID string, testSetID string, onTest func(*models.TestResult) error) (*models.TestReport, error) {
	head, _, err := fe.streamReportWithLimit(ctx, testRunID, testSetID, 0, fe.effectiveMaxItemBytes(), onTest)
	if err != nil {
		return nil, err
	}
	return head, nil
}

func (fe *TestReport) streamReportWithLimit(
	ctx context.Context,
	testRunID string,
	testSetID string,
	fileLimit int64,
	maxItem int64,
	onTest func(*models.TestResult) error,
) (*models.TestReport, streamMeta, error) {
	path := filepath.Join(fe.Path, testRunID)
	reportName := testSetID + "-report"

	f, expectedSize, detected, err := yaml.OpenRecordingFileAnyBounded(ctx, fe.recording(), path, reportName, fe.Format, fileLimit)
	if err != nil {
		utils.LogError(fe.Logger, err, "failed to read the test-set report", zap.String("reportName", reportName), zap.String("session", filepath.Base(path)))
		return nil, streamMeta{}, err
	}

	fallbackLimit := boundedFallbackBytes
	if fileLimit > 0 && fileLimit < fallbackLimit {
		fallbackLimit = fileLimit
	}

	if detected == yaml.FormatJSON && expectedSize > 0 && expectedSize <= fallbackLimit {
		if hasDuplicateJSONTestsKey(ctx, f) {
			_ = f.Close()
			return fe.boundedFallbackStream(ctx, path, reportName, fallbackLimit, 0, onTest)
		}
		if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
			_ = f.Close()
			return nil, streamMeta{}, seekErr
		}
	}

	guard := &fileGuardReader{
		ctx:          ctx,
		r:            f,
		expectedSize: expectedSize,
		maxBytes:     fileLimit,
	}
	br := bufio.NewReaderSize(guard, readBufferSize)

	emitted := 0
	wrappedOnTest := onTest
	if onTest != nil {
		wrappedOnTest = func(tc *models.TestResult) error {
			cbErr := onTest(tc)
			if cbErr == nil {
				emitted++
			}
			return cbErr
		}
	}

	var (
		head *models.TestReport
		meta streamMeta
	)
	if detected == yaml.FormatJSON {
		head, meta, err = streamJSONReport(ctx, br, maxItem, wrappedOnTest)
	} else {
		head, meta, err = streamYAMLReport(ctx, br, maxItem, wrappedOnTest)
	}

	if err == nil && !meta.stoppedEarly {
		if verr := guard.verifyComplete(); verr != nil {
			_ = f.Close()
			utils.LogError(fe.Logger, verr, "failed to read the test-set report", zap.String("reportName", reportName), zap.String("session", filepath.Base(path)))
			return nil, meta, verr
		}
	}
	_ = f.Close()

	// If a single test item or head field exceeded maxItem, or uses cross-item
	// YAML anchors / root merge keys / duplicate JSON tests keys on a file
	// within min(fileLimit, boundedFallbackBytes), fall back to a bounded full
	// decode so valid reports still succeed identically without double-emitting
	// tests already delivered to onTest.
	if err != nil && shouldBoundedFallback(err) && expectedSize <= fallbackLimit {
		return fe.boundedFallbackStream(ctx, path, reportName, fallbackLimit, emitted, onTest)
	}

	if err != nil {
		return &models.TestReport{}, meta, err
	}
	return head, meta, nil
}

func shouldBoundedFallback(err error) bool {
	if errors.Is(err, safeyaml.ErrSizeChanged) || safeyaml.IsRefused(err) {
		return false
	}
	return errors.Is(err, ErrItemTooLarge) ||
		errors.Is(err, errCrossItemAnchor) ||
		errors.Is(err, errRootMergeTests) ||
		errors.Is(err, errDuplicateJSONTests)
}

func (fe *TestReport) boundedFallbackStream(
	ctx context.Context,
	path string,
	reportName string,
	fallbackLimit int64,
	skipCount int,
	onTest func(*models.TestResult) error,
) (*models.TestReport, streamMeta, error) {
	var meta streamMeta
	data, detected, err := yaml.ReadRecordingFileAnyBounded(ctx, fe.recording(), path, reportName, fe.Format, fallbackLimit)
	if err != nil {
		utils.LogError(fe.Logger, err, "failed to read the test-set report", zap.String("reportName", reportName), zap.String("session", filepath.Base(path)))
		return nil, meta, err
	}
	var doc models.TestReport
	if detected == yaml.FormatJSON {
		err = json.Unmarshal(data, &doc)
	} else {
		dec := yamlLib.NewDecoder(bytes.NewReader(data))
		if derr := dec.Decode(&doc); derr != nil && !errors.Is(derr, io.EOF) {
			err = derr
		}
	}
	if err != nil {
		return &models.TestReport{}, meta, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, err)
	}
	meta.hasTests = doc.Tests != nil
	meta.nonNilEmpty = doc.Tests != nil && len(doc.Tests) == 0
	if skipCount < 0 {
		skipCount = 0
	}
	for i := skipCount; i < len(doc.Tests); i++ {
		if cerr := ctx.Err(); cerr != nil {
			return nil, meta, cerr
		}
		if onTest != nil {
			tc := doc.Tests[i]
			if cbErr := onTest(&tc); cbErr != nil {
				if errors.Is(cbErr, ErrStopIteration) {
					meta.stoppedEarly = true
					break
				}
				return nil, meta, cbErr
			}
		}
	}
	doc.Tests = nil
	return &doc, meta, nil
}

// fileGuardReader enforces context cancellation and exact expectedSize
// matching safeyaml.readAll (returning safeyaml.ErrSizeChanged on growth or
// truncation).
type fileGuardReader struct {
	ctx          context.Context
	r            io.Reader
	expectedSize int64
	maxBytes     int64
	totalRead    int64
	eof          bool
}

func (g *fileGuardReader) Read(p []byte) (int, error) {
	if err := g.ctx.Err(); err != nil {
		return 0, err
	}
	if g.eof {
		return 0, io.EOF
	}
	n, err := g.r.Read(p)
	if n > 0 {
		g.totalRead += int64(n)
		if g.totalRead > g.expectedSize {
			return 0, safeyaml.ErrSizeChanged
		}
		if g.maxBytes > 0 && g.totalRead > g.maxBytes {
			return 0, safeyaml.NewRefusedError(fmt.Sprintf("larger than the %s keploy reads", formatByteSize(g.maxBytes)))
		}
	}
	if errors.Is(err, io.EOF) {
		g.eof = true
		if g.totalRead != g.expectedSize {
			return 0, safeyaml.ErrSizeChanged
		}
	}
	return n, err
}

func (g *fileGuardReader) verifyComplete() error {
	if g.eof {
		if g.totalRead != g.expectedSize {
			return safeyaml.ErrSizeChanged
		}
		return nil
	}
	var buf [1]byte
	for {
		n, err := g.r.Read(buf[:])
		if n > 0 {
			g.totalRead += int64(n)
			if g.totalRead > g.expectedSize {
				return safeyaml.ErrSizeChanged
			}
		}
		if errors.Is(err, io.EOF) {
			g.eof = true
			if g.totalRead != g.expectedSize {
				return safeyaml.ErrSizeChanged
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func formatByteSize(n int64) string {
	switch {
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%d GiB", n>>30)
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}
