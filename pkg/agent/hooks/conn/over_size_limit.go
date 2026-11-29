package conn

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// DefaultMaxTestCaseAssetBytes is the default per-asset byte cap (256 MiB)
// used for streamed multipart capture when neither KEPLOY_MAX_TESTCASE_ASSET_BYTES
// nor a server-advertised limit is set.
const DefaultMaxTestCaseAssetBytes int64 = 256 << 20

// MultipartCaptureFramingHeadroom is added on top of the asset cap when
// bounding the full multipart/form-data wire stream so boundary framing and
// small text fields beside a max-size file part still fit.
const MultipartCaptureFramingHeadroom int64 = 2 << 20

var (
	// serverAssetCapState holds -1 when unknown, 0 when the server advertised
	// unlimited, or >0 for the server-advertised positive cap (single atomic to
	// prevent torn reads between known/value).
	serverAssetCapState atomic.Int64
	configuredSpoolDir  atomic.Value // stores string
)

func init() {
	serverAssetCapState.Store(-1)
}

// SetServerMaxTestCaseAssetBytes records the server-advertised per-asset cap
// from X-Keploy-Upload-Accepts (testcase-assets;max-bytes=<N>). When known and
// positive (e.g. SaaS 16 MiB), the agent uses it as the default spool cap and
// enforces client-can-only-lower semantics. When known and 0 (self-hosted
// unlimited), the agent defaults to unlimited unless KEPLOY_MAX_TESTCASE_ASSET_BYTES
// sets a positive lower bound. Pass known=false to clear.
func SetServerMaxTestCaseAssetBytes(limit int64, known bool) {
	if !known || limit < 0 {
		serverAssetCapState.Store(-1)
		return
	}
	serverAssetCapState.Store(limit)
}

// MultipartSpoolCapBytes returns the effective per-asset cap (in bytes) for
// streamed multipart capture, or 0 for unlimited.
//
// Resolution order:
//   - Server cap advertised (X-Keploy-Upload-Accepts): if positive (e.g. SaaS
//     16 MiB), the env var can only lower it (0 or higher values clamp to the
//     server cap); if 0 (self-hosted unlimited), unset or 0 yields 0 while a
//     positive env var lowers it.
//   - No server cap advertised (standalone OSS / pre-handshake):
//     KEPLOY_MAX_TESTCASE_ASSET_BYTES=0 yields 0 (unlimited), positive yields
//     that cap, and unset/invalid yields DefaultMaxTestCaseAssetBytes (256 MiB).
func MultipartSpoolCapBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("KEPLOY_MAX_TESTCASE_ASSET_BYTES"))
	envSet := false
	var envVal int64
	if raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			envSet = true
			envVal = n
		}
	}

	if srv := serverAssetCapState.Load(); srv >= 0 {
		if srv > 0 {
			if envSet && envVal > 0 && envVal < srv {
				return envVal
			}
			return srv
		}
		// Server advertised 0 (unlimited): client can still lower with >0.
		if envSet && envVal > 0 {
			return envVal
		}
		return 0
	}

	if envSet {
		return envVal
	}
	return DefaultMaxTestCaseAssetBytes
}

// SetSpoolDir configures an explicit on-disk directory (for example inside
// keploy's recording data directory) for multipart spool and extracted part
// temp files. Pass "" to clear.
func SetSpoolDir(dir string) {
	configuredSpoolDir.Store(strings.TrimSpace(dir))
}

// SpoolTempDir returns a writable directory for multipart spool and extracted
// part temp files. On Linux distros where /tmp is tmpfs (RAM-backed), using
// /tmp would charge multi-hundred-MiB spools to RAM/cgroup memory, so when
// neither KEPLOY_SPOOL_DIR, SetSpoolDir, nor an explicit TMPDIR env var is
// set, it prefers an on-disk directory under $HOME/.keploy/spool before
// falling back to os.TempDir().
func SpoolTempDir() string {
	candidates := make([]string, 0, 4)
	if envDir := strings.TrimSpace(os.Getenv("KEPLOY_SPOOL_DIR")); envDir != "" {
		candidates = append(candidates, envDir)
	}
	if v, ok := configuredSpoolDir.Load().(string); ok && v != "" {
		candidates = append(candidates, v)
	}
	if tmpEnv := strings.TrimSpace(os.Getenv("TMPDIR")); tmpEnv != "" {
		candidates = append(candidates, tmpEnv)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".keploy", "spool"))
	}
	for _, dir := range candidates {
		if err := os.MkdirAll(dir, 0o700); err == nil {
			return dir
		}
	}
	return ""
}

// MaxTestCaseBodySize is the most of one body, a request's or a response's,
// that the HTTP/1 ingress holds to record an exchange as a test case: half of
// MaxTestCaseSize, so that an exchange's two bodies stay within it together.
// A body larger than it is forwarded whole, and its exchange is not recorded
// (NoteOverSizeLimit, BodyLimit).
const MaxTestCaseBodySize = MaxTestCaseSize / 2

// SizeLimit is one of keploy's limits on what one test case holds: an exchange
// over it is forwarded as ever, and not recorded as a test case
// (NoteOverSizeLimit). TestCaseLimit and BodyLimit are fixed;
// MultipartSpoolLimit is controlled by KEPLOY_MAX_TESTCASE_ASSET_BYTES (0 = no
// limit) and bounded by any server-advertised asset cap.
type SizeLimit int

const (
	// TestCaseLimit: an exchange's request and response together over
	// MaxTestCaseSize: their bodies decoded (Content-Encoding) as the
	// capture reads them, a gRPC call's messages as it decodes them (their
	// text, which can be several times their wire size), or, as the HTTP/1
	// ingress holds the exchange, its heads and bodies.
	TestCaseLimit SizeLimit = iota
	// BodyLimit: a request's or a response's body, as the HTTP/1 ingress
	// reads it, over MaxTestCaseBodySize.
	BodyLimit
	// MultipartSpoolLimit: a disk-spooled multipart/form-data request body
	// over the configured KEPLOY_MAX_TESTCASE_ASSET_BYTES cap (plus framing
	// headroom), or over the server's advertised asset cap.
	MultipartSpoolLimit
)

// Bytes is the limit's size in bytes.
func (l SizeLimit) Bytes() int {
	switch l {
	case BodyLimit:
		return MaxTestCaseBodySize
	case MultipartSpoolLimit:
		capBytes := MultipartSpoolCapBytes()
		if capBytes <= 0 {
			return 0
		}
		if capBytes > math.MaxInt {
			return math.MaxInt
		}
		return int(capBytes)
	default:
		return MaxTestCaseSize
	}
}

// Why is why the recording's console says an exchange over l is not recorded
// (models.NotRecordedCall.Why): one sentence for every exchange over l, so the
// console says a call over it once, and counts its repeats.
func (l SizeLimit) Why() string {
	switch l {
	case BodyLimit:
		return "its request or response body is over " + mib(l.Bytes()) + ", the most of one body keploy reads to record a test case"
	case MultipartSpoolLimit:
		capBytes := MultipartSpoolCapBytes()
		if capBytes <= 0 {
			capBytes = DefaultMaxTestCaseAssetBytes
		}
		return "its multipart request body is over " + mib64(capBytes) + ", the multipart asset spool limit (configure KEPLOY_MAX_TESTCASE_ASSET_BYTES; 0 means no limit)"
	default:
		return "its request and response together, as keploy holds them, are over " + mib(l.Bytes()) + ", the most keploy records in one test case"
	}
}

// overSizeWarnEvery is how often, past the first, a request over a size limit
// is warned of as it comes: the recording's summary counts them all.
const overSizeWarnEvery = 1024

// mib is n bytes in mebibytes, as a limit is said: "5 MiB", "2.5 MiB".
func mib(n int) string {
	return mib64(int64(n))
}

func mib64(n int64) string {
	return strconv.FormatFloat(float64(n)/(1<<20), 'f', -1, 64) + " MiB"
}

// TellNotRecorded is what the line that tells that req is not recorded as a
// test case says of it (utils.GetReqMeta: its method, host, path's shape, path
// tag and query names), and it hands the recording's client the request, why
// it is not recorded, and the same path tag (syncMock NoteNotRecorded,
// models.NotRecordedPart): the client's console prints its path beside the
// tag, so the user can tell which request the line is about, which the line's
// shape alone does not say (GET /{} names /events and /poll alike). The one
// builder of what the console is told of a request the ingress served and did
// not record, whatever its reason.
func TellNotRecorded(ctx context.Context, req *http.Request, why string) map[string]string {
	meta := utils.GetReqMeta(ctx, req)
	if req != nil && req.URL != nil {
		syncMock.FromContextOrGlobal(ctx).NoteNotRecorded(models.NotRecordedCall{
			Method:    req.Method,
			Path:      req.URL.EscapedPath(),
			QueryKeys: meta["query keys"],
			PathTag:   meta["path_tag"],
			Why:       why,
		})
	}
	return meta
}

// NoteOverSizeLimit counts req, which the app was served and a capture leaves
// out because the exchange is over limit, unless the recording's filters
// (opts) leave req out anyway: on the manager ctx carries
// (syncMock NoteOverSizeLimit), named by its method, its path's shape and its
// path tag, for the recording's summary; and on the recording's console, by
// its path beside the same tag, with why (TellNotRecorded). The first such
// request of the agent's life and every overSizeWarnEvery-th are said at WARN
// as they come. A capture that leaves an exchange out for its size calls it
// once, where it decides: never for an exchange a pause of the memory guard
// cost, which is counted as that.
//
// The filters read req as Capture reads it: the ingress's request carries its
// host in req.Host alone, and the request Capture is handed (parsed from its
// dump) in its Host header too, which a filter on headers can match.
func NoteOverSizeLimit(ctx context.Context, logger *zap.Logger, req *http.Request, opts models.IncomingOptions, limit SizeLimit) {
	if req == nil || req.URL == nil {
		return
	}
	filtered := req
	if len(opts.Filters) > 0 && req.Host != "" && req.Header.Get("Host") == "" {
		withHost := *req
		withHost.Header = req.Header.Clone()
		if withHost.Header == nil {
			withHost.Header = http.Header{}
		}
		withHost.Header.Set("Host", req.Host)
		filtered = &withHost
	}
	if IsFiltered(logger, filtered, opts) {
		return
	}
	noteOverSizeLimit(ctx, logger, req, limit)
}

// NoteGRPCOverSizeLimit is NoteOverSizeLimit of a gRPC call to path (its
// :path, "/package.Service/Method") over limit. A gRPC call is a POST, and
// no filter of the recording reads it.
func NoteGRPCOverSizeLimit(ctx context.Context, logger *zap.Logger, path string, limit SizeLimit) {
	noteOverSizeLimit(ctx, logger, &http.Request{Method: http.MethodPost, URL: &url.URL{Path: path}}, limit)
}

// noteOverSizeLimit is NoteOverSizeLimit of a request whose filters its
// caller has read already.
func noteOverSizeLimit(ctx context.Context, logger *zap.Logger, req *http.Request, limit SizeLimit) {
	mgr := syncMock.FromContextOrGlobal(ctx)
	if !mgr.Recording() {
		// No recording takes it: its recording has ended and none has
		// started since. Counted as a request no recording took, as
		// HandOn counts one, not as one a recording lost to its size.
		mgr.NoteNotCaptured()
		return
	}
	call := models.WithPathTag(req.Method+" "+utils.URLPathShape(req.URL), models.URLPathTag(ctx, req.Method, req.URL))
	n := mgr.NoteOverSizeLimit(call)
	TellNotRecorded(ctx, req, limit.Why())
	if logger != nil && (n == 1 || n%overSizeWarnEvery == 0) {
		logger.Warn("agent: a request the app served was not recorded as a test case: "+limit.Why()+"; the recording's summary counts every such request",
			zap.String("call", call),
			zap.Int("limit_bytes", limit.Bytes()),
			zap.Uint64("over_size_limit_so_far", n),
			zap.String("next_step", models.OverSizeLimitNextStep))
	}
}
