package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// httpStartHerdTrack is attached to the request context while running a
// RunStartHerdMiss probe so any lost-claim retry or disk/store read error
// forces StartHerdNothingThereDoNotShare.
type httpStartHerdTrack struct {
	nonShareable atomic.Bool
}

const maxHTTPStartHerdMissMeta = 256

type httpStartHerdMissMeta struct {
	phase      string
	candidates int
}

func (h *HTTP) recordHTTPStartHerdMissMeta(shape string, diag *matchDiag) {
	if h == nil || shape == "" {
		return
	}
	phase := models.MatchPhaseSchema
	candidates := 0
	if diag != nil {
		if diag.phase != "" && diag.phase != models.MatchPhaseNoMocks {
			phase = diag.phase
		}
		if diag.candidates > 0 {
			candidates = diag.candidates
		} else if len(diag.pool) > 0 {
			candidates = len(diag.pool)
		}
	}
	if candidates <= 0 {
		// RunStartHerdMiss shares only when at least one HTTP recording is
		// staged in the store, so a shared miss never means "no mocks".
		candidates = 1
	}
	key := sha256.Sum256([]byte(shape))
	h.startHerdMu.Lock()
	if h.startHerdMissMeta == nil || len(h.startHerdMissMeta) >= maxHTTPStartHerdMissMeta {
		h.startHerdMissMeta = make(map[[32]byte]httpStartHerdMissMeta, 16)
	}
	h.startHerdMissMeta[key] = httpStartHerdMissMeta{phase: phase, candidates: candidates}
	h.startHerdMu.Unlock()
}

func (h *HTTP) lookupHTTPStartHerdMissMeta(shape string) httpStartHerdMissMeta {
	if h == nil || shape == "" {
		return httpStartHerdMissMeta{phase: models.MatchPhaseSchema, candidates: 1}
	}
	key := sha256.Sum256([]byte(shape))
	h.startHerdMu.Lock()
	meta, ok := h.startHerdMissMeta[key]
	h.startHerdMu.Unlock()
	if !ok || meta.candidates <= 0 || meta.phase == "" || meta.phase == models.MatchPhaseNoMocks {
		return httpStartHerdMissMeta{phase: models.MatchPhaseSchema, candidates: 1}
	}
	return meta
}

type httpStartHerdTrackKey struct{}

var httpStartHerdProbeCount atomic.Int64

// HTTPStartHerdProbeCount reports how many HTTP/1.1 outside-of-test probes ran
// inside integrations.RunStartHerdMiss (read-only test helper proving a 200-
// caller unrecorded burst runs 1 probe instead of 200).
func HTTPStartHerdProbeCount() int64 { return httpStartHerdProbeCount.Load() }

func withHTTPStartHerdTrack(ctx context.Context, tr *httpStartHerdTrack) context.Context {
	if tr == nil {
		return ctx
	}
	return context.WithValue(ctx, httpStartHerdTrackKey{}, tr)
}

func noteHTTPStartHerdNonShareable(ctx context.Context) {
	if ctx == nil {
		return
	}
	if tr, ok := ctx.Value(httpStartHerdTrackKey{}).(*httpStartHerdTrack); ok && tr != nil {
		tr.nonShareable.Store(true)
	}
}

func appendHerdField(b *strings.Builder, s string) {
	b.WriteString(strconv.Itoa(len(s)))
	b.WriteByte(':')
	b.WriteString(s)
	b.WriteByte('|')
}

func appendHerdBool(b *strings.Builder, v bool) {
	if v {
		b.WriteString("1|")
	} else {
		b.WriteString("0|")
	}
}

func appendHerdStringSlice(b *strings.Builder, xs []string) {
	b.WriteString(strconv.Itoa(len(xs)))
	b.WriteByte('[')
	if len(xs) > 1 {
		cp := make([]string, len(xs))
		copy(cp, xs)
		sort.Strings(cp)
		xs = cp
	}
	for _, s := range xs {
		appendHerdField(b, s)
	}
	b.WriteByte(']')
}

func appendHerdStringMap(b *strings.Builder, m map[string][]string) {
	if len(m) == 0 {
		b.WriteString("0{}")
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString(strconv.Itoa(len(keys)))
	b.WriteByte('{')
	for _, k := range keys {
		appendHerdField(b, k)
		appendHerdStringSlice(b, m[k])
	}
	b.WriteByte('}')
}

// buildHTTPStartHerdCallShape builds an unambiguous, length-prefixed canonical
// key (LATER-5 points #6 and #7) containing every field HTTP/1.1's full match
// decision compares: mode/options flags, live destination, TLS bit, method,
// URL path + escaped path + raw query, every header key and value (sorted by
// lowercase key), exact body length + SHA-256 digest, and active noise maps.
// RunStartHerdMiss hashes CallShape with SHA-256 immediately so raw headers
// and credentials never stay in cache memory.
func buildHTTPStartHerdCallShape(
	ctx context.Context,
	input *req,
	db integrations.MockMemDb,
	exactForCall, outsideForCall bool,
	headerNoise, bodyNoise map[string][]string,
	urlNoise []string,
	opts models.OutgoingOptions,
) string {
	if input == nil || input.url == nil {
		return ""
	}
	var b strings.Builder
	b.Grow(256)
	appendHerdField(&b, "http1-start-herd-v1")
	appendHerdBool(&b, exactForCall)
	appendHerdBool(&b, outsideForCall)
	appendHerdBool(&b, provenswitch.On())
	appendHerdBool(&b, opts.DisableAutoURLDynamic)
	appendHerdBool(&b, opts.NoiseDetection())
	appendHerdBool(&b, opts.NoiseStrict())
	appendHerdBool(&b, opts.DisableStatefulMocks)
	appendHerdBool(&b, opts.DisableMockCorrelation)
	appendHerdBool(&b, hasURLRedaction())
	appendHerdBool(&b, integrations.TolerateAbsentHeaderKeysFor(db))
	appendHerdBool(&b, integrations.S12Background(db))
	appendHerdBool(&b, input.tls)

	liveDest := liveDestination(ctx, input)
	appendHerdField(&b, liveDest.host)
	appendHerdField(&b, liveDest.key)

	appendHerdField(&b, input.method)
	appendHerdField(&b, input.url.Path)
	appendHerdField(&b, input.url.EscapedPath())
	appendHerdField(&b, input.url.RawQuery)

	if len(input.header) == 0 {
		b.WriteString("0H{}")
	} else {
		type hdrEntry struct {
			lk   string
			orig string
		}
		entries := make([]hdrEntry, 0, len(input.header))
		for k := range input.header {
			entries = append(entries, hdrEntry{lk: strings.ToLower(k), orig: k})
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].lk != entries[j].lk {
				return entries[i].lk < entries[j].lk
			}
			return entries[i].orig < entries[j].orig
		})
		b.WriteString(strconv.Itoa(len(entries)))
		b.WriteString("H{")
		for _, e := range entries {
			appendHerdField(&b, e.lk)
			vals := input.header[e.orig]
			b.WriteString(strconv.Itoa(len(vals)))
			b.WriteByte('[')
			for _, v := range vals {
				appendHerdField(&b, v)
			}
			b.WriteByte(']')
		}
		b.WriteByte('}')
	}

	b.WriteString(strconv.Itoa(len(input.body)))
	b.WriteByte(':')
	if len(input.body) > 0 {
		sum := sha256.Sum256(input.body)
		b.WriteString(hex.EncodeToString(sum[:]))
	}
	b.WriteByte('|')

	appendHerdStringMap(&b, headerNoise)
	appendHerdStringMap(&b, bodyNoise)
	appendHerdStringSlice(&b, urlNoise)

	if len(input.headerValueOnly) == 0 {
		b.WriteString("0V[]")
	} else {
		vkeys := make([]string, 0, len(input.headerValueOnly))
		for k, on := range input.headerValueOnly {
			if on {
				vkeys = append(vkeys, k)
			}
		}
		sort.Strings(vkeys)
		b.WriteString("V")
		appendHerdStringSlice(&b, vkeys)
	}
	return b.String()
}

// canUseHTTPStartHerdMiss reports whether an outside-of-test HTTP/1.1 call is
// eligible to coalesce cold misses through integrations.RunStartHerdMiss.
// Refuses learn rounds, dry/verifying matches, env-rewrites, mock-replay
// sessions, active once-series chains, login/person calls (which consult
// parser-local mutable trackers), and sets with open-at-stop mocks.
func (h *HTTP) canUseHTTPStartHerdMiss(
	ctx context.Context,
	input *req,
	db, base integrations.MockMemDb,
	followNext string,
	opts models.OutgoingOptions,
) bool {
	if h == nil || h.disableStartHerd.Load() || httpCompareBypassFastPaths.Load() || input == nil || input.url == nil || db == nil {
		return false
	}
	if opts.Learn || h.verifying() || isDryMatch(ctx) || envrewrite.Active(ctx) ||
		integrations.MockReplaySession(db) {
		return false
	}
	if followNext != "" {
		return false
	}
	if !h.isHTTPOutsideTestAnyMode(db, base) {
		return false
	}
	for k := range input.header {
		if models.IsLoginWallHeader(strings.ToLower(k)) {
			return false
		}
	}
	liveH := buildLiveHeaderLower(input.header)
	if models.RequestPersonIdentity(liveH, string(input.body)) != "" {
		return false
	}
	if h.hasOpenAtStopHTTPMocks(db) {
		return false
	}
	return true
}

// classifyHTTPStartHerdResult maps the completed whole-decision outcome of an
// HTTP/1.1 probe to RunStartHerdMiss's explicit three-way StartHerdProbeResult
// (LATER-4 and LATER-5 points #1, #2, #3):
//   - matched hit -> StartHerdFound
//   - any ambiguous tie, variable/cursor/kept/strict/pause refusal, extra call,
//     moved/restaged/unheld view, incomplete/deferred window, lost-claim retry,
//     or non-shareable track mark -> StartHerdNothingThereDoNotShare
//   - pure "nothing there" miss -> StartHerdNothingThere
func classifyHTTPStartHerdResult(
	ok bool,
	stub *models.Mock,
	ambiguousRedacted bool,
	lmiss *learnMiss,
	diag *matchDiag,
	extra int,
	restaged func() bool,
	db integrations.MockMemDb,
	track *httpStartHerdTrack,
) integrations.StartHerdProbeResult {
	if ok && stub != nil {
		return integrations.StartHerdFound
	}
	if ambiguousRedacted || lmiss != nil || extra != 0 {
		return integrations.StartHerdNothingThereDoNotShare
	}
	if track != nil && track.nonShareable.Load() {
		return integrations.StartHerdNothingThereDoNotShare
	}
	if restaged != nil && restaged() {
		return integrations.StartHerdNothingThereDoNotShare
	}
	if integrations.CallViewMoved(db) || integrations.UnheldWhy(db) != "" {
		return integrations.StartHerdNothingThereDoNotShare
	}
	if integrations.WindowMissAnnotation(db, models.HTTP) != "" {
		return integrations.StartHerdNothingThereDoNotShare
	}
	if diag != nil {
		if diag.variable != nil || diag.answered != nil || diag.keptOnly ||
			diag.outsidePauseRefused ||
			diag.strictSchemaCandidate || diag.phase == models.MatchPhaseStrict ||
			len(diag.schemaMatched) > 0 {
			return integrations.StartHerdNothingThereDoNotShare
		}
	}
	return integrations.StartHerdNothingThere
}
