package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net"
	stdhttp "net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/sigv4"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
)

const (
	maxDynamicBodyBytes    = 1 << 20 // 1 MiB cap for XML/multipart/large JSON dynamic diffing
	maxDynamicTextBytes    = 64 << 10
	maxDynamicBindings     = 4096
	maxBipartitePairChecks = 4096
	maxBipartiteDFSSteps   = 16384
)

var errClockRuleOnlyDiff = errors.New("clock rule only diff")

type dynamicMatchCandidate struct {
	mock                    *models.Mock
	fields                  []string
	recVals                 []string
	liveVals                []string
	timePairs               [][2]string
	pairs                   []dynamicEchoPair
	boundHits               int
	anyLiveBound            bool
	anyUnclear              bool
	unclearCount            int
	diffCount               int
	equalLeaves             int
	equalLeavesScored       bool
	anyEarlierAnswerUnclear bool
	allUnclearIndexIncomp   bool
	unclearAllPlainOpaque   bool
	allUnclearMeasured      bool
	unclearInURL            bool
	unclearInPath           bool
	unclearInQuery          bool
	queryCursorDiff         bool
	queryCursorParam        string
	queryCursorLiveVal      string
	writePathDigitsDiff     bool
	pathLongIDExempt        bool
	allTimeDiffs            bool
	hasTimeDiff             bool
	exactTZTimeDiffs        bool
	allTimeDiffsExactTZ     bool
	hasClockMismatch        bool
	equalClockDateWrongDist bool
	hasNonDateOrTimeDiff    bool
	hasMarkedNoiseExcuse    bool
	allMaskedURLUnclear     bool
	loginTokenRenewal       bool
	workloadClaimDiffs      int
	hasDatedShortNum        bool
	datedShortNumDist       uint64
	bodyReordered           bool
	hasOverlapText          bool
	unclearField            string
	unclearReason           string
	clockZonePin            *dynamicval.ClockZonePin
}

type dynamicEchoPair struct {
	recorded string
	live     string
	noBind   bool
}

type dynamicValBindingSlot struct{ scopeRev uint64 }

// dynamicValTestBindings remembers bijective (recorded -> live) dynamic value
// pairs for the currently open test so a follow-up call in the same test carrying
// the same freshly minted value finds its matching recording and rejects
// conflicting swaps. Scoped strictly to an exact-serving test stamp and cleared
// on test change and on WhenRestaged so state never bleeds across tests, sets,
// or processes in scoped mock replay.
type liveAnswerEntry struct {
	rec      *models.Mock
	answered *models.Mock
	pairs    []dynamicEchoPair
}

type liveReadBucketKey struct {
	method   string
	destHost string
	destKey  string
	path     string
	loginKey string
	dateSig  string
}

type liveServedReadEntry struct {
	rec      *models.Mock
	answered *models.Mock
	liveMock *models.Mock
	liveDest destination
	livePath string
	pairs    []dynamicEchoPair
}

const maxLiveReadEntriesPerBucket = 32

type dynamicValTestBindings struct {
	mu             sync.RWMutex
	testStamp      uint64
	lastEpoch      uint64
	lastTest       string
	lastCursor     integrations.MockCursor
	hasLastCursor  bool
	viewStamps     map[any]uint64
	stampOpenedAt  map[uint64]time.Time
	curStamp       uint64
	recToLive      map[string]string
	liveToRec      map[string]string
	lookalikeMocks map[string]struct{}
	liveAnswers    map[[32]byte]liveAnswerEntry
	exactWrites    map[[32]byte]*models.Mock
	liveReads      map[liveReadBucketKey][]liveServedReadEntry
	liveReadCount  int
	hooked         bool
}

type servedInReplaySlot struct{ scopeRev uint64 }

type servedInReplayTracker struct {
	mu                sync.RWMutex
	lastEpoch         uint64
	served            map[string]struct{}
	servedByLookalike map[string]struct{}
	servedOwnExact    map[string]struct{}
	servedDateSig     map[string]string
	takenByOtherWords map[string]*models.Mock
	reclaimedOnce     map[string]bool
	hooked            bool
}

func servedInReplayFor(mockDb integrations.MockMemDb) *servedInReplayTracker {
	if mockDb == nil {
		return nil
	}
	epoch, hasEpoch := integrations.StagingEpochOf(mockDb)
	if !hasEpoch || epoch == 0 || !integrations.KeptGeneration(epoch) {
		return nil
	}
	slot := servedInReplaySlot{scopeRev: httpScopedKeepRev(mockDb)}
	v, kept := integrations.Keep(mockDb, slot, func() any {
		return &servedInReplayTracker{}
	})
	if !kept {
		return nil
	}
	tr, ok := v.(*servedInReplayTracker)
	if !ok || tr == nil {
		return nil
	}
	tr.mu.Lock()
	if epoch < tr.lastEpoch {
		tr.mu.Unlock()
		return nil
	}
	if epoch > tr.lastEpoch {
		tr.lastEpoch = epoch
		tr.served = nil
		tr.servedByLookalike = nil
		tr.servedOwnExact = nil
		tr.servedDateSig = nil
		tr.takenByOtherWords = nil
		tr.reclaimedOnce = nil
	}
	needHook := !tr.hooked
	if needHook {
		tr.hooked = true
	}
	tr.mu.Unlock()
	if needHook {
		integrations.WhenRestaged(mockDb, slot, func() {
			tr.mu.Lock()
			tr.lastEpoch = 0
			tr.served = nil
			tr.servedByLookalike = nil
			tr.servedOwnExact = nil
			tr.servedDateSig = nil
			tr.takenByOtherWords = nil
			tr.reclaimedOnce = nil
			tr.hooked = false
			tr.mu.Unlock()
		})
	}
	return tr
}

func (tr *servedInReplayTracker) recordServedWithDateSig(name, dateSig string) {
	if tr == nil || name == "" {
		return
	}
	tr.mu.Lock()
	if tr.served == nil {
		tr.served = make(map[string]struct{}, 16)
	}
	tr.served[name] = struct{}{}
	if dateSig != "" {
		if tr.servedDateSig == nil {
			tr.servedDateSig = make(map[string]string, 16)
		}
		tr.servedDateSig[name] = dateSig
	}
	tr.mu.Unlock()
}

func (tr *servedInReplayTracker) recordServedByLookalikeWithDateSig(name, dateSig string) {
	if tr == nil || name == "" {
		return
	}
	tr.mu.Lock()
	if tr.served == nil {
		tr.served = make(map[string]struct{}, 16)
	}
	tr.served[name] = struct{}{}
	if tr.servedByLookalike == nil {
		tr.servedByLookalike = make(map[string]struct{}, 8)
	}
	tr.servedByLookalike[name] = struct{}{}
	if dateSig != "" {
		if tr.servedDateSig == nil {
			tr.servedDateSig = make(map[string]string, 16)
		}
		tr.servedDateSig[name] = dateSig
	}
	tr.mu.Unlock()
}

func (tr *servedInReplayTracker) servedDateSigOf(name string) (string, bool) {
	if tr == nil || name == "" {
		return "", false
	}
	tr.mu.RLock()
	sig, ok := tr.servedDateSig[name]
	tr.mu.RUnlock()
	return sig, ok
}

func (tr *servedInReplayTracker) wasServedInReplay(name string) bool {
	if tr == nil || name == "" {
		return false
	}
	tr.mu.RLock()
	_, ok := tr.served[name]
	tr.mu.RUnlock()
	return ok
}

func (tr *servedInReplayTracker) recordServedOwnExact(name string) {
	if tr == nil || name == "" {
		return
	}
	tr.mu.Lock()
	if tr.servedOwnExact == nil {
		tr.servedOwnExact = make(map[string]struct{}, 16)
	}
	tr.servedOwnExact[name] = struct{}{}
	tr.mu.Unlock()
}

func (tr *servedInReplayTracker) wasServedOwnExact(name string) bool {
	if tr == nil || name == "" {
		return false
	}
	tr.mu.RLock()
	_, ok := tr.servedOwnExact[name]
	tr.mu.RUnlock()
	return ok
}

func (tr *servedInReplayTracker) wasServedByLookalike(name string) bool {
	if tr == nil || name == "" {
		return false
	}
	tr.mu.RLock()
	_, ok := tr.servedByLookalike[name]
	tr.mu.RUnlock()
	return ok
}

func (tr *servedInReplayTracker) clearServedByLookalike(name string) {
	if tr == nil || name == "" {
		return
	}
	tr.mu.Lock()
	delete(tr.servedByLookalike, name)
	tr.mu.Unlock()
}

const maxLiveAnswerEntriesPerTest = 4096

// canonicalRepeatRequestURI strips per-call AWS SigV4 presigned query signing
// fields (date, signature, signed headers, expires, session token) and
// replaces X-Amz-Credential with its stable caller identity (or a fixed masked
// marker when the credential itself was masked) so presigned URL repeats
// compare caller identity rather than per-call signature text.
func canonicalRepeatRequestURI(rawURI string, noise *util.NoiseChecker) string {
	if rawURI == "" || !strings.Contains(strings.ToLower(rawURI), "x-amz-credential=") {
		return rawURI
	}
	qIdx := strings.IndexByte(rawURI, '?')
	if qIdx < 0 {
		return rawURI
	}
	base := rawURI[:qIdx]
	rawQuery := rawURI[qIdx+1:]
	frag := ""
	if fIdx := strings.IndexByte(rawQuery, '#'); fIdx >= 0 {
		frag = rawQuery[fIdx:]
		rawQuery = rawQuery[:fIdx]
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return rawURI
	}
	cred := q.Get(sigv4.AmzCredential)
	if cred == "" {
		for k, vs := range q {
			if strings.EqualFold(k, sigv4.AmzCredential) && len(vs) > 0 {
				cred = vs[0]
				break
			}
		}
	}
	id, kind := authid.IdentityFromQuery(q)
	maskedCred := cred != "" && (authid.IsMasked(cred) || (noise != nil && (noise.IsNoisy(cred) || noise.IsNoisyWithin(cred))))
	if kind != authid.KindSigV4 && !maskedCred {
		return rawURI
	}
	if maskedCred {
		id = "masked"
	}
	clean := make(url.Values, len(q))
	for k, vs := range q {
		switch strings.ToLower(k) {
		case "x-amz-credential", "x-amz-date", "x-amz-signature",
			"x-amz-security-token", "x-amz-signedheaders", "x-amz-expires":
			continue
		default:
			clean[k] = vs
		}
	}
	clean.Set("x-amz-authid", id)
	return base + "?" + clean.Encode() + frag
}

func classifyLiveRepeatIdentityHeader(raw string, noise *util.NoiseChecker) (id string, kind authid.Kind, rawTrimmed string) {
	rawTrimmed = strings.TrimSpace(raw)
	if rawTrimmed == "" {
		return "", authid.KindUnknown, ""
	}
	id, kind = authid.IdentityRecorded(rawTrimmed, noise)
	return id, kind, rawTrimmed
}

type repeatIdentityProfile struct {
	known       map[string]string
	unknown     map[string]string
	unknownSig  string
	unknownKeys string
}

func buildRecordedRepeatIdentityProfile(m *models.Mock) repeatIdentityProfile {
	prof := repeatIdentityProfile{
		known:   make(map[string]string),
		unknown: make(map[string]string),
	}
	if m == nil || m.Spec.HTTPReq == nil {
		return prof
	}
	var nc *util.NoiseChecker
	if len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	hdr := m.Spec.HTTPReq.Header
	hasSigV4 := false
	for hk, v := range hdr {
		if strings.EqualFold(strings.TrimSpace(hk), "authorization") {
			tv := strings.TrimSpace(v)
			if _, kind, _ := classifyLiveRepeatIdentityHeader(tv, nc); kind == authid.KindSigV4 {
				hasSigV4 = true
				break
			}
			if len(tv) >= 5 && strings.EqualFold(tv[:5], "AWS4-") {
				hasSigV4 = true
				break
			}
		}
	}
	if !hasSigV4 && strings.Contains(strings.ToLower(m.Spec.HTTPReq.URL), "x-amz-credential=") {
		hasSigV4 = true
	}
	for hk, v := range hdr {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isColdCacheIdentityHeader(lk) {
			continue
		}
		if hasSigV4 && lk == sigv4.SecurityTokenHeader {
			continue
		}
		id, kind, rawTrimmed := classifyLiveRepeatIdentityHeader(v, nc)
		if kind == authid.KindUnknown {
			prof.unknown[lk] = rawTrimmed
		} else {
			prof.known[lk] = string(kind) + ":" + id
		}
	}
	if len(prof.unknown) > 0 {
		keys := make([]string, 0, len(prof.unknown))
		for k := range prof.unknown {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var sigB, keyB strings.Builder
		for _, k := range keys {
			keyB.WriteString(k)
			keyB.WriteByte(0)
			sigB.WriteString(k)
			sigB.WriteByte('=')
			sigB.WriteString(prof.unknown[k])
			sigB.WriteByte(0)
		}
		prof.unknownKeys = keyB.String()
		prof.unknownSig = sigB.String()
	}
	return prof
}

func stringMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

// liveCallRepeatKey hashes every part of the live HTTP request that identifies
// "the same live call" for repeat tracking: method, destination, canonical URI,
// request-meaning headers (Range, X-Amz-Target, SOAPAction,
// X-HTTP-Method-Override, Content-Range, X-Amz-Copy-Source, Content-Type media
// type), stable caller identity from authid.Identity (never per-call
// signatures, timestamps, nonces, or session tokens), and body bytes, without
// retaining full request bodies in memory.
func liveCallRepeatKey(input *req, live destination) ([32]byte, bool) {
	var zero [32]byte
	if input == nil {
		return zero, false
	}
	h := sha256.New()
	writePart := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writePart(input.method)
	writePart(live.host)
	writePart(live.key)
	rawURI := ""
	if input.url != nil {
		rawURI = input.url.RequestURI()
	}
	writePart(canonicalRepeatRequestURI(rawURI, nil))
	if len(input.header) > 0 {
		hasSigV4 := false
		for hk, vs := range input.header {
			if strings.EqualFold(strings.TrimSpace(hk), "authorization") {
				if _, kind := authid.Identity(strings.Join(vs, ",")); kind == authid.KindSigV4 {
					hasSigV4 = true
					break
				}
			}
		}
		if !hasSigV4 && strings.Contains(strings.ToLower(rawURI), "x-amz-credential=") {
			if _, kind := authid.IdentityFromURL(rawURI); kind == authid.KindSigV4 {
				hasSigV4 = true
			}
		}
		keys := make([]string, 0, len(input.header))
		normVals := make(map[string]string, len(input.header))
		for hk, vs := range input.header {
			lk := strings.ToLower(strings.TrimSpace(hk))
			if models.IsRequestMeaningHeader(lk) {
				val := strings.TrimSpace(strings.Join(vs, ","))
				if lk == "content-type" {
					val = mediaTypeKey(val)
				}
				normVals["m:"+lk] = val
				keys = append(keys, "m:"+lk)
			} else if isColdCacheIdentityHeader(lk) {
				if hasSigV4 && lk == sigv4.SecurityTokenHeader {
					continue
				}
				rawVal := strings.TrimSpace(strings.Join(vs, ","))
				id, kind := authid.Identity(rawVal)
				if kind == authid.KindUnknown {
					// Live requests are never masked; keep distinct unreadable
					// live tokens apart instead of collapsing them to one key.
					normVals["l:"+lk] = "raw:" + rawVal
				} else {
					normVals["l:"+lk] = string(kind) + ":" + id
				}
				keys = append(keys, "l:"+lk)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			writePart(k)
			writePart(normVals[k])
		}
	}
	_, _ = h.Write([]byte{1})
	_, _ = h.Write(input.body)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, true
}

func sameRecordedHTTPRequestShapeForLiveRepeat(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return false
	}
	if a == b {
		return true
	}
	ra, rb := a.Spec.HTTPReq, b.Spec.HTTPReq
	if ra == nil || rb == nil || ra.Method != rb.Method {
		return false
	}
	var ncA, ncB *util.NoiseChecker
	if len(a.Noise) > 0 && strings.Contains(strings.ToLower(ra.URL), "x-amz-credential=") {
		ncA = util.NewNoiseChecker(a.Noise)
	}
	if len(b.Noise) > 0 && strings.Contains(strings.ToLower(rb.URL), "x-amz-credential=") {
		ncB = util.NewNoiseChecker(b.Noise)
	}
	if canonicalRepeatRequestURI(ra.URL, ncA) != canonicalRepeatRequestURI(rb.URL, ncB) {
		return false
	}
	if !sameDestination(recordedDestination(a), recordedDestination(b)) {
		return false
	}
	if !bytes.Equal(recordedBody(ra), recordedBody(rb)) {
		return false
	}
	collectMeaning := func(hdr map[string]string) map[string]string {
		out := make(map[string]string)
		for hk, v := range hdr {
			lk := strings.ToLower(strings.TrimSpace(hk))
			if models.IsRequestMeaningHeader(lk) {
				if lk == "content-type" {
					out[lk] = mediaTypeKey(v)
				} else {
					out[lk] = strings.TrimSpace(v)
				}
			}
		}
		return out
	}
	return stringMapsEqual(collectMeaning(ra.Header), collectMeaning(rb.Header))
}

// selectNextUnusedLiveRepeatMock chooses the next unused own recording matching
// prevRec in recorded order. When prevRec carries a masked or unreadable login
// header (authid.KindUnknown), it prefers an unused own recording with the
// exact same masked text first; only if NO two recordings of this request in
// the set share the same masked text (indicating per-call changing signatures
// or tokens under secret masking) does it advance to the next unused recording
// in recorded order, so a fixed masked token of one user never crosses to
// another user's recording.
// httpActiveRecordedWindow returns the open test's recorded [start, end]
// window under exact serving (SequenceViewOf) or window serving
// (CurrentTestWindow). Returns false when no active test window is set.
func httpActiveRecordedWindow(mockDb integrations.MockMemDb) (time.Time, time.Time, bool) {
	if mockDb == nil {
		return time.Time{}, time.Time{}, false
	}
	if sv, ok := integrations.SequenceViewOf(mockDb); ok && !sv.Start.IsZero() && !sv.End.IsZero() {
		return sv.Start, sv.End, true
	}
	ws, we := mockDb.CurrentTestWindow()
	if !ws.IsZero() && !we.IsZero() {
		return ws, we, true
	}
	return time.Time{}, time.Time{}, false
}

// httpMockInRecordedWindow reports whether m's recorded request timestamp lies
// within [winStart, winEnd]. Undated mocks or zero windows return true.
func httpMockInRecordedWindow(m *models.Mock, winStart, winEnd time.Time) bool {
	if m == nil || winStart.IsZero() || winEnd.IsZero() {
		return true
	}
	req := m.Spec.ReqTimestampMock
	if req.IsZero() {
		return true
	}
	return !req.Before(winStart) && !req.After(winEnd)
}

func selectNextUnusedLiveRepeatMock(prevRec *models.Mock, pool []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb) *models.Mock {
	if prevRec == nil {
		return nil
	}
	prevProf := buildRecordedRepeatIdentityProfile(prevRec)
	var firstMaskedShape *models.Mock
	prevOwned := own == nil || own(prevRec)
	cs, hasCursor := mockDb.(integrations.MockCursor)
	winStart, winEnd, hasWin := httpActiveRecordedWindow(mockDb)
	requireInWin := false
	if hasWin {
		for _, m := range pool {
			if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || (integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name)) {
				continue
			}
			if prevOwned {
				if own != nil && !own(m) {
					continue
				}
			} else {
				if m.Name == prevRec.Name {
					continue
				}
				if hasCursor && (m.TestModeInfo.Consume == models.ConsumeCursorSaturate || m.TestModeInfo.Consume == models.ConsumeReuse) && cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2) > 0 {
					continue
				}
			}
			if httpMockInRecordedWindow(m, winStart, winEnd) {
				requireInWin = true
				break
			}
		}
	}
	for _, m := range pool {
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || (integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name)) {
			continue
		}
		if prevOwned {
			if own != nil && !own(m) {
				continue
			}
			if !prevRec.TestModeInfo.Concurrent && m.TestModeInfo.Concurrent {
				continue
			}
		} else {
			if m.Name == prevRec.Name {
				continue
			}
			if hasCursor && (m.TestModeInfo.Consume == models.ConsumeCursorSaturate || m.TestModeInfo.Consume == models.ConsumeReuse) && cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2) > 0 {
				continue
			}
		}
		if requireInWin && !httpMockInRecordedWindow(m, winStart, winEnd) {
			continue
		}
		if !sameRecordedHTTPRequestShapeForLiveRepeat(prevRec, m) {
			continue
		}
		mp := buildRecordedRepeatIdentityProfile(m)
		if !stringMapsEqual(prevProf.known, mp.known) {
			continue
		}
		if stringMapsEqual(prevProf.unknown, mp.unknown) {
			return m
		}
		if firstMaskedShape == nil && len(prevProf.unknown) > 0 && prevProf.unknownKeys == mp.unknownKeys {
			firstMaskedShape = m
		}
	}
	if firstMaskedShape == nil || len(prevProf.unknown) == 0 {
		return nil
	}
	// Check across all recordings of this request in the set (consumed + unused)
	// whether any two distinct recordings share the same masked text.
	seenNames := make(map[string]struct{}, 8)
	seenPtrs := make(map[*models.Mock]struct{}, 8)
	seenMasked := make(map[string]struct{}, 8)
	duplicateMasked := false
	checkMock := func(cand *models.Mock) {
		if duplicateMasked || cand == nil || cand.Spec.HTTPReq == nil {
			return
		}
		if cand.Name != "" {
			if _, done := seenNames[cand.Name]; done {
				return
			}
			seenNames[cand.Name] = struct{}{}
		} else {
			if _, done := seenPtrs[cand]; done {
				return
			}
			seenPtrs[cand] = struct{}{}
		}
		if !sameRecordedHTTPRequestShapeForLiveRepeat(prevRec, cand) {
			return
		}
		cp := buildRecordedRepeatIdentityProfile(cand)
		if !stringMapsEqual(prevProf.known, cp.known) || prevProf.unknownKeys != cp.unknownKeys {
			return
		}
		if _, dup := seenMasked[cp.unknownSig]; dup {
			duplicateMasked = true
			return
		}
		seenMasked[cp.unknownSig] = struct{}{}
	}
	checkMock(prevRec)
	for _, m := range pool {
		if m == nil || hasVariables(m) || (integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name)) {
			continue
		}
		if prevOwned && own != nil && !own(m) {
			continue
		}
		checkMock(m)
	}
	if consumed, oneView := integrations.ConsumedInCallView(mockDb); oneView {
		for _, cm := range consumed {
			if cm == nil || hasVariables(cm) {
				continue
			}
			if prevOwned && own != nil && !own(cm) {
				continue
			}
			checkMock(cm)
		}
	}
	if duplicateMasked {
		return nil
	}
	return firstMaskedShape
}

type dynamicBindingSnapshot struct {
	store     *dynamicValTestBindings
	testStamp uint64
}

func (s dynamicBindingSnapshot) hasLive(liveVal string) bool {
	if s.store == nil || s.testStamp == 0 || liveVal == "" {
		return false
	}
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	if s.store.testStamp != s.testStamp || len(s.store.liveToRec) == 0 {
		return false
	}
	_, ok := s.store.liveToRec[liveVal]
	return ok
}

func (s dynamicBindingSnapshot) isEmpty() bool {
	if s.store == nil || s.testStamp == 0 {
		return true
	}
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	return s.store.testStamp != s.testStamp || len(s.store.liveToRec) == 0
}

func (s dynamicBindingSnapshot) hasAnyBoundLiveToken(input *req) bool {
	if s.isEmpty() || input == nil {
		return false
	}
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	if s.store.testStamp != s.testStamp || len(s.store.liveToRec) == 0 {
		return false
	}
	if input.url != nil {
		for _, seg := range strings.Split(input.url.Path, "/") {
			if seg != "" {
				if _, ok := s.store.liveToRec[seg]; ok {
					return true
				}
			}
		}
		for _, vs := range input.url.Query() {
			for _, v := range vs {
				if _, ok := s.store.liveToRec[v]; ok {
					return true
				}
			}
		}
	}
	if len(input.body) > 0 {
		if doc, ok := input.decodedJSON(); ok {
			var found bool
			var walk func(v interface{})
			walk = func(v interface{}) {
				if found {
					return
				}
				switch x := v.(type) {
				case string:
					if _, ok := s.store.liveToRec[x]; ok {
						found = true
					}
				case map[string]interface{}:
					for _, val := range x {
						walk(val)
					}
				case []interface{}:
					for _, elem := range x {
						walk(elem)
					}
				}
			}
			walk(doc)
			if found {
				return true
			}
		}
	}
	return false
}

func (s dynamicBindingSnapshot) lookup(recVal, liveVal string) (bound, conflict bool) {
	if s.store == nil || s.testStamp == 0 {
		return false, false
	}
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	if s.store.testStamp != s.testStamp || (len(s.store.recToLive) == 0 && len(s.store.liveToRec) == 0) {
		return false, false
	}
	if prevLive, ok := s.store.recToLive[recVal]; ok {
		if prevLive == liveVal {
			return true, false
		}
		return false, true
	}
	if prevRec, ok := s.store.liveToRec[liveVal]; ok && prevRec != recVal {
		return false, true
	}
	return false, false
}

func sameMockCursor(a, b integrations.MockCursor) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

type exactViewIDReader interface {
	ExactViewID() uint64
}

type exactViewStampKey uint64

func dynamicValBindingsFor(mockDb integrations.MockMemDb) (*dynamicValTestBindings, uint64, bool) {
	if mockDb == nil || !integrations.ExactServing(mockDb) {
		return nil, 0, false
	}
	epoch, hasEpoch := integrations.StagingEpochOf(mockDb)
	if !hasEpoch || epoch == 0 || !integrations.KeptGeneration(epoch) {
		return nil, 0, false
	}
	sv, hasSV := integrations.SequenceViewOf(mockDb)
	slot := dynamicValBindingSlot{scopeRev: httpScopedKeepRev(mockDb)}
	v, kept := integrations.Keep(mockDb, slot, func() any {
		return &dynamicValTestBindings{}
	})
	if !kept {
		return nil, 0, false
	}
	st, ok := v.(*dynamicValTestBindings)
	if !ok || st == nil {
		return nil, 0, false
	}
	st.mu.Lock()
	if epoch < st.lastEpoch {
		st.mu.Unlock()
		return nil, 0, false
	}
	if epoch > st.lastEpoch {
		st.lastEpoch = epoch
		st.lastTest = ""
		st.lastCursor = nil
		st.hasLastCursor = false
		st.viewStamps = nil
		st.stampOpenedAt = nil
	}
	var stamp uint64
	var stampKey any
	var keyByID bool
	if hasSV && sv.Cursor != nil {
		if idr, ok := sv.Cursor.(exactViewIDReader); ok {
			if id := idr.ExactViewID(); id != 0 {
				stampKey = exactViewStampKey(id)
				keyByID = true
			}
		}
		if stampKey == nil && reflect.TypeOf(sv.Cursor).Comparable() {
			stampKey = sv.Cursor
		}
	}
	if stampKey != nil {
		if existing, ok := st.viewStamps[stampKey]; ok {
			stamp = existing
		} else {
			st.curStamp++
			stamp = st.curStamp
			if st.viewStamps == nil {
				st.viewStamps = make(map[any]uint64, 8)
			} else if len(st.viewStamps) >= 8 {
				var oldestKey any
				var oldestVal uint64
				for k, v := range st.viewStamps {
					if oldestKey == nil || v < oldestVal {
						oldestKey = k
						oldestVal = v
					}
				}
				if oldestKey != nil {
					delete(st.viewStamps, oldestKey)
					delete(st.stampOpenedAt, oldestVal)
				}
			}
			st.viewStamps[stampKey] = stamp
			if st.stampOpenedAt == nil {
				st.stampOpenedAt = make(map[uint64]time.Time, 8)
			}
			st.stampOpenedAt[stamp] = time.Now()
			st.lastTest = sv.Test
			if keyByID {
				st.lastCursor = nil
				st.hasLastCursor = false
			} else {
				st.lastCursor = sv.Cursor
				st.hasLastCursor = true
			}
		}
	} else {
		cursorChanged := false
		if hasSV && sv.Cursor != nil {
			cursorChanged = !st.hasLastCursor || !sameMockCursor(st.lastCursor, sv.Cursor)
		}
		if st.curStamp == 0 || sv.Test != st.lastTest || cursorChanged {
			st.lastTest = sv.Test
			st.lastCursor = sv.Cursor
			st.hasLastCursor = hasSV && sv.Cursor != nil
			st.curStamp++
			if st.stampOpenedAt == nil {
				st.stampOpenedAt = make(map[uint64]time.Time, 8)
			}
			st.stampOpenedAt[st.curStamp] = time.Now()
		}
		stamp = st.curStamp
	}
	needHook := !st.hooked
	if needHook {
		st.hooked = true
	}
	st.mu.Unlock()
	if needHook {
		integrations.WhenRestaged(mockDb, slot, func() {
			st.mu.Lock()
			st.testStamp = 0
			st.lastEpoch = 0
			st.lastTest = ""
			st.lastCursor = nil
			st.hasLastCursor = false
			st.viewStamps = nil
			st.stampOpenedAt = nil
			st.recToLive = nil
			st.liveToRec = nil
			st.lookalikeMocks = nil
			st.liveAnswers = nil
			st.exactWrites = nil
			st.liveReads = nil
			st.liveReadCount = 0
			st.hooked = false
			st.mu.Unlock()
		})
	}
	return st, stamp, true
}

func (b *dynamicValTestBindings) snapshot(testStamp uint64) dynamicBindingSnapshot {
	if b == nil || testStamp == 0 {
		return dynamicBindingSnapshot{}
	}
	b.mu.RLock()
	cur := b.testStamp
	b.mu.RUnlock()
	if testStamp < cur {
		return dynamicBindingSnapshot{}
	}
	if testStamp > cur {
		b.mu.Lock()
		if testStamp < b.testStamp {
			b.mu.Unlock()
			return dynamicBindingSnapshot{}
		}
		if testStamp > b.testStamp {
			b.testStamp = testStamp
			b.recToLive = nil
			b.liveToRec = nil
			b.lookalikeMocks = nil
			b.liveAnswers = nil
			b.exactWrites = nil
			b.liveReads = nil
			b.liveReadCount = 0
		}
		b.mu.Unlock()
	}
	return dynamicBindingSnapshot{store: b, testStamp: testStamp}
}

func (b *dynamicValTestBindings) recordLookalikeAnswer(testStamp uint64, mockName string, liveKey [32]byte, hasLiveKey bool, rec, answered *models.Mock, pairs []dynamicEchoPair) {
	if b == nil || testStamp == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if testStamp < b.testStamp {
		return
	}
	if testStamp > b.testStamp {
		b.testStamp = testStamp
		b.recToLive = nil
		b.liveToRec = nil
		b.lookalikeMocks = nil
		b.liveAnswers = nil
		b.exactWrites = nil
		b.liveReads = nil
		b.liveReadCount = 0
	}
	if mockName != "" {
		if b.lookalikeMocks == nil {
			b.lookalikeMocks = make(map[string]struct{}, 8)
		}
		b.lookalikeMocks[mockName] = struct{}{}
	}
	if hasLiveKey && answered != nil {
		if b.liveAnswers == nil {
			b.liveAnswers = make(map[[32]byte]liveAnswerEntry, 8)
		}
		if _, exists := b.liveAnswers[liveKey]; exists || len(b.liveAnswers) < maxLiveAnswerEntriesPerTest {
			var pairsCopy []dynamicEchoPair
			if len(pairs) > 0 {
				pairsCopy = append([]dynamicEchoPair(nil), pairs...)
			}
			b.liveAnswers[liveKey] = liveAnswerEntry{
				rec:      rec,
				answered: answered.ShallowCopy(),
				pairs:    pairsCopy,
			}
		}
	}
}

func (b *dynamicValTestBindings) wasLookalikeClaim(testStamp uint64, mockName string) bool {
	if b == nil || testStamp == 0 || mockName == "" {
		return false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.testStamp != testStamp || len(b.lookalikeMocks) == 0 {
		return false
	}
	_, ok := b.lookalikeMocks[mockName]
	return ok
}

func (b *dynamicValTestBindings) clearLookalikeClaim(testStamp uint64, mockName string) {
	if b == nil || testStamp == 0 || mockName == "" {
		return
	}
	b.mu.Lock()
	if b.testStamp == testStamp && len(b.lookalikeMocks) > 0 {
		delete(b.lookalikeMocks, mockName)
	}
	b.mu.Unlock()
}

func (b *dynamicValTestBindings) recordExactWrite(testStamp uint64, liveKey [32]byte, hasLiveKey bool, rec *models.Mock) {
	if b == nil || testStamp == 0 || !hasLiveKey || rec == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if testStamp < b.testStamp {
		return
	}
	if testStamp > b.testStamp {
		b.testStamp = testStamp
		b.recToLive = nil
		b.liveToRec = nil
		b.lookalikeMocks = nil
		b.liveAnswers = nil
		b.exactWrites = nil
		b.liveReads = nil
		b.liveReadCount = 0
	}
	if b.exactWrites == nil {
		b.exactWrites = make(map[[32]byte]*models.Mock, 8)
	}
	if _, exists := b.exactWrites[liveKey]; exists || len(b.exactWrites) < maxLiveAnswerEntriesPerTest {
		b.exactWrites[liveKey] = rec
	}
}

func (b *dynamicValTestBindings) lookupExactWrite(testStamp uint64, liveKey [32]byte, hasLiveKey bool) *models.Mock {
	if b == nil || testStamp == 0 || !hasLiveKey {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.testStamp != testStamp || len(b.exactWrites) == 0 {
		return nil
	}
	return b.exactWrites[liveKey]
}

// lookupExactLiveReadRepeat returns the earlier in-test answer for an exact
// repeat of a GET/HEAD request (keyed by liveCallRepeatKey: whole method,
// host/destination, path, query, body, authid login, and request-meaning
// headers, with no placeholders) after normal repeat doors have missed.
// Never fires for writes, message deliveries, or outside-test calls.
func lookupExactLiveReadRepeat(input *req, live destination, mockDb integrations.MockMemDb) *models.Mock {
	if input == nil || (input.method != "GET" && input.method != "HEAD") {
		return nil
	}
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	if bindingStore == nil || testStamp == 0 {
		return nil
	}
	lk, hasLK := liveCallRepeatKey(input, live)
	if !hasLK {
		return nil
	}
	prev, hit := bindingStore.lookupLiveAnswer(testStamp, lk, true)
	if !hit || prev.answered == nil || models.IsMessageDelivery(prev.rec) || models.IsMessageDelivery(prev.answered) {
		return nil
	}
	return prev.answered
}

// lookupExactLiveBareReceiptWriteRepeat returns the earlier in-test answer for
// an exact repeat of a clock-bearing or lock-renewal bare-receipt write (e.g.
// an app whose clock counts whole seconds sending the identical statement
// twice in the same second while a test is open). Never fires for reads,
// data-carrying writes, message deliveries, or outside-test calls.
func lookupExactLiveBareReceiptWriteRepeat(input *req, live destination, mockDb integrations.MockMemDb) *models.Mock {
	if input == nil || isReadOnlyHTTPInput(input) {
		return nil
	}
	isLock := httpInputIsLockRenewal(input)
	if !isLock && !requestHasClockDateOrTime(input) {
		return nil
	}
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	if bindingStore == nil || testStamp == 0 {
		return nil
	}
	lk, hasLK := liveCallRepeatKey(input, live)
	if !hasLK {
		return nil
	}
	if prev, hit := bindingStore.lookupLiveAnswer(testStamp, lk, true); hit && prev.answered != nil && prev.rec != nil &&
		!models.IsMessageDelivery(prev.rec) && !models.IsMessageDelivery(prev.answered) &&
		isHTTPDataFreeWrite(input, prev.rec) {
		return prev.answered
	}
	if isLock {
		if prevExact := bindingStore.lookupExactWrite(testStamp, lk, true); prevExact != nil &&
			!models.IsMessageDelivery(prevExact) && isHTTPDataFreeWrite(input, prevExact) {
			if hydrated, err := withResponse(prevExact); err == nil && hydrated != nil {
				return hydrated
			}
		}
	}
	return nil
}

// liveRequestLoginKey returns the normalized login identity key for input
// using authid.Identity (keeping unknown raw tokens distinct so two callers
// never collapse onto one bucket).
func liveRequestLoginKey(input *req) string {
	if input == nil || len(input.header) == 0 {
		return ""
	}
	rawURI := ""
	if input.url != nil {
		rawURI = input.url.RequestURI()
	}
	hasSigV4 := false
	for hk, vs := range input.header {
		if strings.EqualFold(strings.TrimSpace(hk), "authorization") {
			if _, kind := authid.Identity(strings.Join(vs, ",")); kind == authid.KindSigV4 {
				hasSigV4 = true
				break
			}
		}
	}
	if !hasSigV4 && strings.Contains(strings.ToLower(rawURI), "x-amz-credential=") {
		if _, kind := authid.IdentityFromURL(rawURI); kind == authid.KindSigV4 {
			hasSigV4 = true
		}
	}
	var keys []string
	vals := make(map[string]string, 2)
	for hk, vs := range input.header {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isColdCacheIdentityHeader(lk) {
			continue
		}
		if hasSigV4 && lk == sigv4.SecurityTokenHeader {
			continue
		}
		rawVal := strings.TrimSpace(strings.Join(vs, ","))
		id, kind := authid.Identity(rawVal)
		if kind == authid.KindUnknown {
			vals[lk] = "raw:" + rawVal
		} else {
			vals[lk] = string(kind) + ":" + id
		}
		keys = append(keys, lk)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(vals[k])
		sb.WriteByte('\n')
	}
	return sb.String()
}

// liveReadDateSignature collects verbatim plain calendar dates (and delimited
// embedded date keys) carried in URL path segments, query parameters, or a
// small JSON/form body so reads with different dates sit in separate buckets
// and never reuse a recording already spent on another fixed date.
func liveReadDateSignature(input *req) string {
	if input == nil {
		return ""
	}
	var parts []string
	addDateToken := func(prefix, v string) {
		if _, ok := parseHTTPPlainDate(v); ok {
			parts = append(parts, prefix+"="+v)
			return
		}
		if _, _, _, ok := parseHTTPYearMonth(v); ok {
			parts = append(parts, prefix+"="+v)
			return
		}
		if _, dateISO, _, ok := parseDelimitedEmbeddedDateKey(v); ok {
			parts = append(parts, prefix+"="+dateISO)
		}
	}
	if input.url != nil {
		if input.url.Path != "" {
			segs := strings.Split(input.url.Path, "/")
			for i, seg := range segs {
				if seg != "" {
					addDateToken("p:"+strconv.Itoa(i), seg)
				}
			}
		}
		if input.url.RawQuery != "" {
			q := input.url.Query()
			qKeys := make([]string, 0, len(q))
			for k := range q {
				qKeys = append(qKeys, k)
			}
			sort.Strings(qKeys)
			for _, k := range qKeys {
				for _, v := range q[k] {
					addDateToken("q:"+k, v)
				}
			}
		}
	}
	if len(input.body) > 0 && len(input.body) <= 65536 {
		if doc, ok := input.decodedJSON(); ok {
			var walk func(prefix string, v interface{})
			walk = func(prefix string, v interface{}) {
				switch x := v.(type) {
				case string:
					addDateToken("b:"+prefix, x)
				case map[string]interface{}:
					ks := make([]string, 0, len(x))
					for k := range x {
						ks = append(ks, k)
					}
					sort.Strings(ks)
					for _, k := range ks {
						walk(prefix+"."+k, x[k])
					}
				case []interface{}:
					for i, elem := range x {
						walk(prefix+"["+strconv.Itoa(i)+"]", elem)
					}
				}
			}
			walk("", doc)
		} else if mediaTypeKey(input.header.Get("Content-Type")) == "application/x-www-form-urlencoded" {
			if vals, err := url.ParseQuery(string(input.body)); err == nil {
				fKeys := make([]string, 0, len(vals))
				for k := range vals {
					fKeys = append(fKeys, k)
				}
				sort.Strings(fKeys)
				for _, k := range fKeys {
					for _, v := range vals[k] {
						addDateToken("f:"+k, v)
					}
				}
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\x00")
}

func makeLiveReadBucketKey(input *req, live destination) (liveReadBucketKey, bool) {
	if input == nil || input.url == nil {
		return liveReadBucketKey{}, false
	}
	if input.method != "GET" && input.method != "HEAD" {
		return liveReadBucketKey{}, false
	}
	// Login, headers, and path count as different, so a non-exact repeat
	// that differs only in app-made values requires query parameters or a body.
	if input.url.RawQuery == "" && len(input.body) == 0 {
		return liveReadBucketKey{}, false
	}
	return liveReadBucketKey{
		method:   input.method,
		destHost: live.host,
		destKey:  live.key,
		path:     input.url.Path,
		loginKey: liveRequestLoginKey(input),
		dateSig:  liveReadDateSignature(input),
	}, true
}

func snapshotLiveReadMock(input *req, live destination, rec *models.Mock, exact bool, liveAt time.Time) *models.Mock {
	if exact && rec != nil {
		return rec
	}
	if input == nil || input.url == nil {
		return nil
	}
	hdr := make(map[string]string, len(input.header))
	for k, vs := range input.header {
		hdr[k] = strings.Join(vs, ",")
	}
	rawURL := input.url.RequestURI()
	if live.host != "" {
		rawURL = "http://" + live.host + rawURL
	}
	var meta map[string]string
	if rec != nil && rec.Spec.Metadata != nil {
		meta = make(map[string]string, len(rec.Spec.Metadata))
		for k, v := range rec.Spec.Metadata {
			meta[k] = v
		}
	}
	return &models.Mock{
		Name: "live-read-snapshot",
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: liveAt,
			HTTPReq: &models.HTTPReq{
				Method: models.Method(input.method),
				URL:    rawURL,
				Header: hdr,
				Body:   string(input.body),
			},
		},
	}
}

func (b *dynamicValTestBindings) recordLiveServedRead(testStamp uint64, input *req, live destination, rec, answered *models.Mock, pairs []dynamicEchoPair, exact bool, liveAt time.Time) {
	if b == nil || testStamp == 0 || answered == nil {
		return
	}
	if models.IsMessageDelivery(rec) || models.IsMessageDelivery(answered) {
		return
	}
	bk, ok := makeLiveReadBucketKey(input, live)
	if !ok {
		return
	}
	liveMock := snapshotLiveReadMock(input, live, rec, exact, liveAt)
	if liveMock == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if testStamp < b.testStamp {
		return
	}
	if testStamp > b.testStamp {
		b.testStamp = testStamp
		b.recToLive = nil
		b.liveToRec = nil
		b.lookalikeMocks = nil
		b.liveAnswers = nil
		b.exactWrites = nil
		b.liveReads = nil
		b.liveReadCount = 0
	}
	if b.liveReadCount >= maxLiveAnswerEntriesPerTest {
		return
	}
	if b.liveReads == nil {
		b.liveReads = make(map[liveReadBucketKey][]liveServedReadEntry, 8)
	}
	if len(b.liveReads[bk]) >= maxLiveReadEntriesPerBucket {
		return
	}
	var pairsCopy []dynamicEchoPair
	if len(pairs) > 0 {
		pairsCopy = append([]dynamicEchoPair(nil), pairs...)
	}
	var storedAnswered *models.Mock
	if exact && len(pairs) == 0 && rec != nil && rec.HasSpilledResponse() {
		// Exact match with no dynamic echoes: keep the spilled recording
		// reference instead of pinning a hydrated HTTPResp copy in RAM;
		// repeat hits hydrate on demand via withResponse.
		storedAnswered = rec
	} else {
		storedAnswered = answered.ShallowCopy()
	}
	b.liveReads[bk] = append(b.liveReads[bk], liveServedReadEntry{
		rec:      rec,
		answered: storedAnswered,
		liveMock: liveMock,
		liveDest: live,
		livePath: input.url.Path,
		pairs:    pairsCopy,
	})
	b.liveReadCount++
}

func (b *dynamicValTestBindings) snapshotLiveReadBucket(testStamp uint64, bk liveReadBucketKey) []liveServedReadEntry {
	if b == nil || testStamp == 0 {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.testStamp != testStamp || len(b.liveReads) == 0 {
		return nil
	}
	entries := b.liveReads[bk]
	if len(entries) == 0 {
		return nil
	}
	out := make([]liveServedReadEntry, len(entries))
	for i, e := range entries {
		if e.answered != nil {
			e.answered = e.answered.ShallowCopy()
		}
		out[i] = e
	}
	return out
}

// isCalendarDateNotNowForLiveRepeat reports whether recVal/liveVal represent
// calendar dates rather than sub-day "now" timestamps taken within the same
// test (dates always count as different for live read repeats).
func isCalendarDateNotNowForLiveRepeat(recVal, liveVal string) bool {
	if recVal == liveVal {
		return false
	}
	if _, ok := parseHTTPPlainDate(recVal); ok {
		return true
	}
	if _, ok := parseHTTPPlainDate(liveVal); ok {
		return true
	}
	rt, rok := parseHTTPInstant(recVal)
	lt, lok := parseHTTPInstant(liveVal)
	if rok && lok {
		// Midnight-only timestamps or timestamps more than 5 minutes apart
		// inside a single test are date/window boundaries, not "now".
		if (rt.Hour() == 0 && rt.Minute() == 0 && rt.Second() == 0 && rt.Nanosecond() == 0) &&
			(lt.Hour() == 0 && lt.Minute() == 0 && lt.Second() == 0 && lt.Nanosecond() == 0) {
			return true
		}
		diff := lt.Sub(rt)
		if diff < 0 {
			diff = -diff
		}
		if diff > 5*time.Minute {
			return true
		}
	}
	return false
}

// liveReadHeadersEqual compares all non-transport request headers strictly so
// a changed custom or request-meaning header counts as a different live read.
func liveReadHeadersEqual(live stdhttp.Header, rec map[string]string, n strictNoise) bool {
	ignore := func(lk string) bool {
		if lk == "host" || lk == "date" || lk == "user-agent" || lk == "connection" ||
			lk == "content-length" || lk == "accept-encoding" || lk == "transfer-encoding" ||
			lk == "keep-alive" || lk == "proxy-connection" || lk == "te" || lk == "trailer" ||
			lk == "upgrade" || isColdCacheIdentityHeader(lk) {
			return true
		}
		if n.header != nil && n.header[lk] {
			return true
		}
		return false
	}
	liveNorm := make(map[string]string, len(live))
	for k, vs := range live {
		lk := strings.ToLower(strings.TrimSpace(k))
		if ignore(lk) {
			continue
		}
		val := strings.TrimSpace(strings.Join(vs, ","))
		if lk == "content-type" {
			val = mediaTypeKey(val)
		}
		liveNorm[lk] = val
	}
	recNorm := make(map[string]string, len(rec))
	for k, v := range rec {
		lk := strings.ToLower(strings.TrimSpace(k))
		if ignore(lk) {
			continue
		}
		val := strings.TrimSpace(v)
		if lk == "content-type" {
			val = mediaTypeKey(val)
		}
		recNorm[lk] = val
	}
	if len(liveNorm) != len(recNorm) {
		return false
	}
	for k, lv := range liveNorm {
		if rv, ok := recNorm[k]; !ok || rv != lv {
			return false
		}
	}
	// Identity and tenant headers (excluded from liveNorm above so refreshed
	// same-caller JWTs/SigV4 tokens still pass) must still match on stable
	// caller identity or verbatim value unless explicitly marked noise.
	recID := make(map[string]string, 2)
	for k, v := range rec {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isColdCacheIdentityHeader(lk) || (n.header != nil && n.header[lk]) {
			continue
		}
		recID[lk] = v
	}
	var liveID stdhttp.Header
	for k, vs := range live {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isColdCacheIdentityHeader(lk) || (n.header != nil && n.header[lk]) {
			continue
		}
		if liveID == nil {
			liveID = make(stdhttp.Header, 2)
		}
		liveID[k] = vs
	}
	if len(recID) > 0 || len(liveID) > 0 {
		if !coldCacheCredentialHeadersEqual(recID, liveID) {
			return false
		}
	}
	return true
}

// diffsAreAppMadeOnlyForLiveRepeat reports whether all strictDiff differences
// between live input and targetMock sit in query/body values judged strictly
// app-made (id, now) with zero path, header, login, known-value, unclear, or
// calendar-date differences.
func diffsAreAppMadeOnlyForLiveRepeat(
	ctx context.Context,
	input *req,
	live destination,
	targetMock *models.Mock,
	n strictNoise,
	baseOpts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) ([]dynamicEchoPair, bool) {
	if input == nil || input.url == nil || targetMock == nil || targetMock.Spec.HTTPReq == nil {
		return nil, false
	}
	recPath, _ := recordedStrictURL(targetMock)
	if recPath != input.url.Path {
		return nil, false
	}
	if !liveReadHeadersEqual(input.header, targetMock.Spec.HTTPReq.Header, n) {
		return nil, false
	}
	diffs := strictDiff(ctx, input, live, targetMock, n)
	if len(diffs) == 0 {
		return nil, true
	}
	for _, f := range diffs {
		p := strings.ToLower(f.diff.Path)
		if p == "method" || p == "host" || p == "destination" ||
			strings.HasPrefix(p, "path") || strings.HasPrefix(p, "header") {
			return nil, false
		}
	}
	opts := baseOpts
	opts.RecordedAt = recordedTimestampOf(targetMock)
	opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
	livePath := input.url.Path
	liveRawQuery := input.url.RawQuery
	liveQuery := input.url.Query()
	cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, targetMock, n, diffs, opts, bindings)
	if !ok || cand.hasClockMismatch || cand.anyUnclear {
		return nil, false
	}
	for i := range cand.fields {
		fp := strings.ToLower(cand.fields[i])
		if strings.HasPrefix(fp, "path") || strings.HasPrefix(fp, "header") {
			return nil, false
		}
	}
	for _, tp := range cand.timePairs {
		if isCalendarDateNotNowForLiveRepeat(tp[0], tp[1]) {
			return nil, false
		}
	}
	return cand.pairs, true
}

// lookupAppMadeLiveReadRepeat finds the earliest earlier live GET/HEAD read in
// the open test that equals input in method, destination, login, headers, path,
// known values, and dates, differing only in values dynamicval calls app-made
// (id, now). When multiple earlier live requests match, returns the first one
// asked in recorded order.
func (h *HTTP) lookupAppMadeLiveReadRepeat(
	ctx context.Context,
	input *req,
	live destination,
	mockDb integrations.MockMemDb,
	n strictNoise,
) (liveServedReadEntry, bool) {
	if input == nil || mockDb == nil || ctx.Err() != nil {
		return liveServedReadEntry{}, false
	}
	if input.method != "GET" && input.method != "HEAD" {
		return liveServedReadEntry{}, false
	}
	if integrations.OutsideTestView(mockDb) {
		return liveServedReadEntry{}, false
	}
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	if bindingStore == nil || testStamp == 0 {
		return liveServedReadEntry{}, false
	}
	bk, ok := makeLiveReadBucketKey(input, live)
	if !ok {
		return liveServedReadEntry{}, false
	}
	entries := bindingStore.snapshotLiveReadBucket(testStamp, bk)
	if len(entries) == 0 {
		return liveServedReadEntry{}, false
	}
	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	// Live-to-live comparison uses an empty binding snapshot because the fresh
	// app-made ID on the repeated live call intentionally differs from the
	// first live call's bound ID.
	var emptyBindings dynamicBindingSnapshot
	for _, entry := range entries {
		if entry.answered == nil || entry.liveMock == nil {
			continue
		}
		if models.IsMessageDelivery(entry.rec) || models.IsMessageDelivery(entry.answered) {
			continue
		}
		if integrations.IsOutsideEveryTestRecording(mockDb, entry.rec) {
			continue
		}
		if !sameDestination(live, entry.liveDest) {
			continue
		}
		if _, match := diffsAreAppMadeOnlyForLiveRepeat(ctx, input, live, entry.liveMock, n, baseOpts, emptyBindings); match {
			return entry, true
		}
	}
	return liveServedReadEntry{}, false
}

// selectNextUnusedAppMadeRepeatMock finds the next unused recording in pool
// whose recorded request matches prevRec in everything except app-made values
// (id, now), preserving recorded order when a test recorded the same logical
// read multiple times with fresh IDs (e.g. twice_id_read).
func (h *HTTP) selectNextUnusedAppMadeRepeatMock(
	ctx context.Context,
	prevRec *models.Mock,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
) *models.Mock {
	if prevRec == nil || prevRec.Spec.HTTPReq == nil || len(pool) == 0 {
		return nil
	}
	prevOwned := own != nil && own(prevRec)
	prevDest := recordedDestination(prevRec)
	prevURL, err := url.Parse(prevRec.Spec.HTTPReq.URL)
	if err != nil {
		return nil
	}
	prevHdr := make(stdhttp.Header, len(prevRec.Spec.HTTPReq.Header))
	for k, v := range prevRec.Spec.HTTPReq.Header {
		prevHdr.Set(k, v)
	}
	prevInput := &req{
		method: string(prevRec.Spec.HTTPReq.Method),
		url:    prevURL,
		header: prevHdr,
		body:   []byte(prevRec.Spec.HTTPReq.Body),
	}
	prevLogin := liveRequestLoginKey(prevInput)
	prevDateSig := liveReadDateSignature(prevInput)
	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	// Both prevRec and candidate m are recorded mocks, so their recorded
	// app-made IDs both appear in IsKnownRecordedValue; clear that recorded-set
	// check for this recorded-to-recorded shape comparison while keeping
	// IsKnownValue (inbound / earlier answers) intact.
	baseOpts.IsKnownRecordedValue = nil
	var emptyBindings dynamicBindingSnapshot
	servedTracker := servedInReplayFor(mockDb)
	winStart, winEnd, hasWin := httpActiveRecordedWindow(mockDb)
	requireInWin := false
	if hasWin {
		for _, m := range pool {
			if m == nil || m == prevRec || m.Spec.HTTPReq == nil || hasVariables(m) {
				continue
			}
			if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
				continue
			}
			if prevOwned && own != nil && !own(m) {
				continue
			}
			if integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name) {
				continue
			}
			if m.Spec.HTTPReq.Method != prevRec.Spec.HTTPReq.Method {
				continue
			}
			if !sameDestination(prevDest, recordedDestination(m)) {
				continue
			}
			if httpMockInRecordedWindow(m, winStart, winEnd) {
				requireInWin = true
				break
			}
		}
	}
	for _, m := range pool {
		if m == nil || m == prevRec || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
			continue
		}
		if prevOwned && own != nil && !own(m) {
			continue
		}
		if integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name) {
			continue
		}
		if m.Spec.HTTPReq.Method != prevRec.Spec.HTTPReq.Method {
			continue
		}
		if !sameDestination(prevDest, recordedDestination(m)) {
			continue
		}
		if requireInWin && !httpMockInRecordedWindow(m, winStart, winEnd) {
			continue
		}
		if sameRecordedHTTPRequestShapeForLiveRepeat(prevRec, m) {
			return m
		}
		mURL, merr := url.Parse(m.Spec.HTTPReq.URL)
		if merr != nil || mURL.Path != prevURL.Path {
			continue
		}
		mHdr := make(stdhttp.Header, len(m.Spec.HTTPReq.Header))
		for k, v := range m.Spec.HTTPReq.Header {
			mHdr.Set(k, v)
		}
		mInput := &req{
			method: string(m.Spec.HTTPReq.Method),
			url:    mURL,
			header: mHdr,
			body:   []byte(m.Spec.HTTPReq.Body),
		}
		if liveRequestLoginKey(mInput) != prevLogin || liveReadDateSignature(mInput) != prevDateSig {
			continue
		}
		if _, match := diffsAreAppMadeOnlyForLiveRepeat(ctx, prevInput, prevDest, mockWithoutReqBodyNoise(m), n, baseOpts, emptyBindings); match {
			return m
		}
	}
	return nil
}

func (b *dynamicValTestBindings) lookupLiveAnswer(testStamp uint64, liveKey [32]byte, hasLiveKey bool) (liveAnswerEntry, bool) {
	if b == nil || testStamp == 0 || !hasLiveKey {
		return liveAnswerEntry{}, false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.testStamp != testStamp || len(b.liveAnswers) == 0 {
		return liveAnswerEntry{}, false
	}
	e, ok := b.liveAnswers[liveKey]
	if !ok || e.answered == nil {
		return liveAnswerEntry{}, false
	}
	e.answered = e.answered.ShallowCopy()
	return e, true
}

func (b *dynamicValTestBindings) record(testStamp uint64, pairs []dynamicEchoPair) {
	if b == nil || testStamp == 0 || len(pairs) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if testStamp < b.testStamp {
		return
	}
	if testStamp > b.testStamp {
		b.testStamp = testStamp
		b.recToLive = nil
		b.liveToRec = nil
		b.lookalikeMocks = nil
		b.liveAnswers = nil
		b.exactWrites = nil
		b.liveReads = nil
		b.liveReadCount = 0
	}
	if b.recToLive == nil {
		b.recToLive = make(map[string]string, len(pairs))
		b.liveToRec = make(map[string]string, len(pairs))
	}
	for _, p := range pairs {
		if p.noBind || p.recorded == "" || p.live == "" || p.recorded == p.live {
			continue
		}
		if len(b.recToLive) >= maxDynamicBindings {
			break
		}
		if prev, exists := b.recToLive[p.recorded]; exists && prev != p.live {
			continue
		}
		if prev, exists := b.liveToRec[p.live]; exists && prev != p.recorded {
			continue
		}
		b.recToLive[p.recorded] = p.live
		b.liveToRec[p.live] = p.recorded
	}
}

type dynamicValOutcome struct {
	clockRefused        bool
	exactElsewhere      bool
	outsidePauseRefused bool
	judged              map[*models.Mock]struct{}
}

// strictDynamicValServe handles dynamic app-minted HTTP/1.1 value matching on
// an in-test strict miss (never on outside-test calls, ahead recordings, or
// failed variable bindings).
//
// Rules enforced:
//   - Options are built once per call via integrations.DynamicValOptions on the
//     held store so Now is pinned once; each candidate sets RecordedAt.
//   - All differing parts (path segments incl. embedded dynamic tokens, query
//     params incl. signed queries, and JSON/form/XML/multipart/text bodies) must
//     be excused; any single VerdictDifferent field (e.g. changed amount or
//     known value from an earlier answer) rejects the candidate.
//   - App-minted candidates (all diffs VerdictAppMinted) are served in recorded
//     order (ranked by open test and shared header rules) with one notice per
//     set.
//   - Unclear candidates (at least one VerdictUnclear, zero VerdictDifferent,
//     including undecoded or over-size-limit bodies) are also served in
//     recorded order with one notice per set naming field and reason.
//   - Remembered per-test (recorded -> live) pairs let later calls in the same
//     test win over recorded order and match the same freshly minted value;
//     matched non-credential, non-timestamp IDs are echoed into a fresh copy of
//     the served response.
func (h *HTTP) strictDynamicValServe(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	near *nearest,
	cachedDiffs map[*models.Mock][]strictField,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	return h.strictDynamicValServeMode(ctx, input, live, pool, own, mockDb, n, statefulMocks, near, cachedDiffs, false, nil)
}

func (h *HTTP) strictDynamicValServeMode(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	near *nearest,
	cachedDiffs map[*models.Mock][]strictField,
	appMadeOwnOnly bool,
	outcome *dynamicValOutcome,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	return h.strictDynamicValServeModeWithPrev(ctx, input, live, pool, own, mockDb, n, statefulMocks, near, cachedDiffs, appMadeOwnOnly, nil, outcome)
}

func (h *HTTP) strictDynamicValServeModeWithPrev(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	near *nearest,
	cachedDiffs map[*models.Mock][]strictField,
	appMadeOwnOnly bool,
	prevRepeatRec *models.Mock,
	outcome *dynamicValOutcome,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	return h.strictDynamicValServeModeWithMetaAndPrev(ctx, input, live, pool, own, mockDb, n, statefulMocks, near, cachedDiffs, appMadeOwnOnly, prevRepeatRec, outcome, nil, "", nil)
}

func (h *HTTP) strictDynamicValServeModeWithMeta(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	near *nearest,
	cachedDiffs map[*models.Mock][]strictField,
	appMadeOwnOnly bool,
	outcome *dynamicValOutcome,
	metaIx *dynamicPoolBucketIndex,
	metaPK string,
	isExcluded func(*models.Mock) bool,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	return h.strictDynamicValServeModeWithMetaAndPrev(ctx, input, live, pool, own, mockDb, n, statefulMocks, near, cachedDiffs, appMadeOwnOnly, nil, outcome, metaIx, metaPK, isExcluded)
}

// giantStrictDefer holds the best non-top-tier dynamicval fit seen during a
// single giant-disk streaming pass so matchGiantStrict never calls
// httpMockDateZoneRank on non-matching mocks. Top-tier (exact-login when live
// carries login AND known-zone when live carries clock date/time) fits serve
// and stop streaming immediately; lower-tier fits are deferred without claiming
// until stream end, preserving login-before-zone order.
type giantStrictDefer struct {
	wantExactLogin bool
	wantKnownZone  bool
	liveH          map[string]string
	now            time.Time
	best           *models.Mock
	bestClockOnly  bool
	bestExactLogin bool
	bestDateRank   uint8
}

func (d *giantStrictDefer) consider(m *models.Mock, clockOnly, exactLogin bool, dateRank uint8) {
	if d == nil || m == nil {
		return
	}
	if d.best == nil {
		d.best = m
		d.bestClockOnly = clockOnly
		d.bestExactLogin = exactLogin
		d.bestDateRank = dateRank
		return
	}
	if clockOnly != d.bestClockOnly {
		if clockOnly {
			d.best = m
			d.bestClockOnly = true
			d.bestExactLogin = exactLogin
			d.bestDateRank = dateRank
		}
		return
	}
	if d.wantExactLogin && exactLogin != d.bestExactLogin {
		if exactLogin {
			d.best = m
			d.bestClockOnly = clockOnly
			d.bestExactLogin = true
			d.bestDateRank = dateRank
		}
		return
	}
	if d.wantKnownZone && dateRank < d.bestDateRank {
		d.best = m
		d.bestClockOnly = clockOnly
		d.bestExactLogin = exactLogin
		d.bestDateRank = dateRank
	}
}

func (h *HTTP) strictDynamicValServeTransient(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	return h.strictDynamicValServeModeCore(ctx, input, live, pool, own, mockDb, n, statefulMocks, nil, nil, false, nil, nil, nil, "", nil, true, nil)
}

func (h *HTTP) strictDynamicValServeTransientDeferred(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	giantDefer *giantStrictDefer,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	return h.strictDynamicValServeModeCore(ctx, input, live, pool, own, mockDb, n, statefulMocks, nil, nil, false, nil, nil, nil, "", nil, true, giantDefer)
}

func (h *HTTP) strictDynamicValServeModeWithMetaAndPrev(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	near *nearest,
	cachedDiffs map[*models.Mock][]strictField,
	appMadeOwnOnly bool,
	prevRepeatRec *models.Mock,
	outcome *dynamicValOutcome,
	metaIx *dynamicPoolBucketIndex,
	metaPK string,
	isExcluded func(*models.Mock) bool,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	return h.strictDynamicValServeModeCore(ctx, input, live, pool, own, mockDb, n, statefulMocks, near, cachedDiffs, appMadeOwnOnly, prevRepeatRec, outcome, metaIx, metaPK, isExcluded, false, nil)
}

func (h *HTTP) strictDynamicValServeModeCore(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	near *nearest,
	cachedDiffs map[*models.Mock][]strictField,
	appMadeOwnOnly bool,
	prevRepeatRec *models.Mock,
	outcome *dynamicValOutcome,
	metaIx *dynamicPoolBucketIndex,
	metaPK string,
	isExcluded func(*models.Mock) bool,
	transientPool bool,
	giantDefer *giantStrictDefer,
) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	if len(pool) == 0 {
		return nil, nil, false, nil
	}
	hasEnvRewrites := envrewrite.Active(ctx)
	baseOpts, _, inboundIdx := httpDynamicValOptions(mockDb)
	baseOpts.AppZone = httpAppZoneOf(ctx)
	pairsTracker := h.headerPreferencePairsFor(mockDb)
	if (baseOpts.IndexIncomplete || len(baseOpts.SkippedBodies) > 0) && pairsTracker != nil &&
		pairsTracker.EmitNoticeOnce("dynamicval_index_incomplete") && h.Logger != nil {
		h.Logger.Info("HTTP replay notice: dynamic-value origin index incomplete or skipped undecodable bodies (reported once per set)",
			zap.Bool("indexIncomplete", baseOpts.IndexIncomplete),
			zap.Strings("skippedBodies", baseOpts.SkippedBodies))
	}

	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	servedTracker := servedInReplayFor(mockDb)
	bindings := bindingStore.snapshot(testStamp)
	marks := h.buildMarkedFieldChecker(mockDb, input, pool, n)
	var learnedMarkCtx *httpLearnedMarkContext
	getLearnedMarkCtx := func() *httpLearnedMarkContext {
		if learnedMarkCtx == nil {
			learnedMarkCtx = h.newHTTPLearnedMarkContext(ctx, input, live, mockDb, pool, func(field string) bool {
				return httpUserNoiseCoversFieldForStrict(field, "", "", n)
			})
		}
		return learnedMarkCtx
	}
	ctx = withHTTPRule5Getter(ctx, func() *integrations.LearnedMarkRule5Lookup {
		return getLearnedMarkCtx().rule5
	})
	deliveredFakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	inputHasDeliveredFake := deliveredFakes != nil && httpInputContainsDeliveredFake(input, deliveredFakes)
	if deliveredFakes != nil {
		ctx = withHTTPDeliveredFakes(ctx, deliveredFakes)
	}

	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}
	ctx = withHTTPWriteColMatcher(ctx, mockDb, pool, input.method, livePath, testStamp)

	var appCands []dynamicMatchCandidate
	var unclearCands []dynamicMatchCandidate
	liveHasBound := bindings.hasAnyBoundLiveToken(input)
	liveHasKnownLogin := hasKnownLiveLogin(input, n)
	livePerson := models.RequestPersonIdentity(buildLiveHeaderLower(input.header), string(input.body))
	cs, hasCursor := mockDb.(integrations.MockCursor)
	cursorStamp := effectiveCursorStamp(mockDb, testStamp)
	mockSpent := mockSpentOf(mockDb)
	spent := spentReaderOf(mockDb)
	now := baseOpts.Now
	if now.IsZero() {
		now = time.Now()
	}
	var knownFromInbound func(string) bool
	if inboundIdx != nil || baseOpts.IsKnownDate != nil {
		knownFromInbound = func(v string) bool { return isKnownDateOrTimeForHTTP(v, baseOpts, inboundIdx) }
	}
	var liveLeaves []uint64
	liveLeavesReady := false
	elbNoise := n
	if !marks.isEmpty() {
		elbNoise = strictNoiseWithoutUserMarks(n)
	}
	getLiveLeaves := func() []uint64 {
		if !liveLeavesReady {
			liveLeaves = input.equalLeafHashes(elbNoise, now, knownFromInbound)
			liveLeavesReady = true
		}
		return liveLeaves
	}
	liveDateSig := ""
	isReadReq := input.method == "GET" || input.method == "HEAD"
	if isReadReq {
		liveDateSig = liveReadDateSignature(input)
	}
	var dynIx *dynamicPoolBucketIndex
	var exactELB *equalLeafBucket
	var exactELBKey string
	if metaIx == nil && !transientPool && !isBucketNarrowed(ctx) && len(pool) > 1 {
		// Reuse the immutable per-test/per-session exact index's equal-leaf
		// bucket whenever an ExactView is armed so consuming recordings never
		// forces O(N^2) rebuilds of dynamicPoolBucketIndex / equalLeafBucket.
		if !hasEnvRewrites && input != nil && input.url != nil {
			if base, _ := ctx.Value(storeBaseKey{}).(integrations.MockMemDb); base != nil {
				sieve := newStrictSieve(input, n)
				noPrint := func() (uint64, bool) { return 0, false }
				if look, okLook, lErr := h.strictIx.of(ctx, base, mockDb, n, sieve, input, false, false, noPrint); lErr == nil && okLook && look.ix != nil {
					pk := sieve.method + " " + sieve.masked
					dynKey := dynExactBucketKey(sieve.method, sieve.masked)
					if look.shared && look.ownedIx != nil && len(look.ownedIx.byURL[sieve.method]) == 0 && len(look.ownedIx.byKey[pk]) >= 2 {
						if b, bErr := look.ownedIx.equalLeafBucketFor(ctx, pk, look.ownedAll, elbNoise); bErr == nil && b != nil {
							exactELB = b
							exactELBKey = dynKey
						}
					} else if !look.shared && len(look.ix.wild[sieve.method]) == 0 && len(look.ix.byPath[pk]) >= 2 {
						if b, bErr := look.ix.equalLeafBucketFor(ctx, pk, elbNoise); bErr == nil && b != nil {
							exactELB = b
							exactELBKey = dynKey
						}
					}
				}
			}
		}
		dynIx = h.dynPoolIx.get(mockDb, pool, n)
	}
	if metaIx != nil && testStamp == 0 && metaIx.gen != 0 {
		cursorStamp = metaIx.gen | (1 << 63)
	} else if dynIx != nil && testStamp == 0 && dynIx.gen != 0 {
		cursorStamp = dynIx.gen | (1 << 63)
	}
	var claimedELB *equalLeafBucket

	// evaluateCandidates evaluates candidate recordings from the equal-leaf
	// index (most equal leaves first, capped at 64 judge runs per call) or
	// falls back to a bounded linear scan when no fixed bucket index applies.
	const maxDynamicJudgeSteps = 64
	var liveWordSkelInit bool
	var liveWordSkel preparedWordSkeleton
	var wordScoreCache map[*models.Mock]wordSkeletonScore
	getLiveWordSkel := func() *preparedWordSkeleton {
		if !liveWordSkelInit {
			liveWordSkelInit = true
			if len(input.body) > 0 && len(input.body) <= maxWordSkeletonBodyBytes {
				liveWordSkel = prepareWordSkeleton(input.body)
				if liveWordSkel.kind != wordSkelKindNone && len(liveWordSkel.fields) > 0 {
					wordScoreCache = make(map[*models.Mock]wordSkeletonScore, 16)
				}
			}
		}
		return &liveWordSkel
	}
	brokeEarly := false
	type queryParamValMemoKey struct{ param, val string }
	var queryParamValMemo map[queryParamValMemoKey]bool
	hasQueryParamValMemo := func(param, val string) bool {
		if param == "" || val == "" {
			return false
		}
		k := queryParamValMemoKey{param: param, val: val}
		if v, ok := queryParamValMemo[k]; ok {
			return v
		}
		v := hasQueryParamValueInRecordedSet(ctx, mockDb, pool, input.method, livePath, param, val)
		if queryParamValMemo == nil {
			queryParamValMemo = make(map[queryParamValMemoKey]bool, 4)
		}
		queryParamValMemo[k] = v
		return v
	}
	var cursorExactChecked, cursorExactElsewhere bool
	hasCursorExactElsewhere := func() bool {
		if cursorExactChecked {
			return cursorExactElsewhere
		}
		exactCheckN := n
		if !n.noiseStrict {
			exactCheckN = unmaskedStrictNoise(n)
		}
		cursorExactElsewhere = h.hasExactCallElsewhereInSet(ctx, input, live, mockDb, exactCheckN)
		cursorExactChecked = true
		return cursorExactElsewhere
	}
	var routePathChecked, routePathRecorded bool
	hasRoutePathMemo := func() bool {
		if routePathChecked {
			return routePathRecorded
		}
		routePathRecorded = h.hasRoutePathInRecordedSet(input, livePath, mockDb, pool)
		routePathChecked = true
		return routePathRecorded
	}
	evaluateCandidates := func(cands []*models.Mock, cursorKey string, allowFastBreak bool, skipMaskedPath string) error {
		if len(cands) == 0 {
			return nil
		}
		livePersonKnown := false
		if livePerson != "" {
			hasSameDest := false
			sameDestKnown := false
			anyDestKnown := false
			for _, cm := range cands {
				if cm == nil || cm.Spec.HTTPReq == nil || hasVariables(cm) || string(cm.Spec.HTTPReq.Method) != input.method {
					continue
				}
				if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, cm, n) {
					continue
				}
				if isExcluded != nil && isExcluded(cm) {
					continue
				}
				isMarkedRepCM := !integrations.OwnedByOpenTest(mockDb, cm) &&
					integrations.IsOutsideEveryTestRecording(mockDb, cm) &&
					(isReadOnlyOrLookupHTTPInput(input) || isHTTPDataFreeWrite(input, cm)) &&
					(len(cm.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(cm))
				if !isBucketRepeatableRead(ctx) && !isMarkedRepCM && dynIx != nil && dynIx.isConsumed(cm) {
					continue
				}
				if !isBucketRepeatableRead(ctx) && !isMarkedRepCM && (mockSpent(cm.Name) || spent(cm)) {
					continue
				}
				if integrations.S12Background(mockDb) && integrations.InBackground(mockDb, cm.Name) {
					continue
				}
				if appMadeOwnOnly && own != nil && !own(cm) {
					continue
				}
				sameDest := sameDestination(live, recordedDestination(cm))
				if sameDest {
					hasSameDest = true
				}
				if h.cachedMockPerson(cm) == livePerson {
					anyDestKnown = true
					if sameDest {
						sameDestKnown = true
						break
					}
				}
			}
			// Never let a foreign-host recording drop same-host candidates.
			if hasSameDest {
				livePersonKnown = sameDestKnown
			} else {
				livePersonKnown = anyDestKnown
			}
		}
		liveHLogin := buildLiveHeaderLower(input.header)
		liveHasLogin := liveHasOutsideLoginHeader(input.header)
		canUnbeatableStopCore := func(m *models.Mock, isOwn, cursorUnserved bool, diffCount int, sourceELB *equalLeafBucket, allowConcurrent bool) bool {
			if !allowFastBreak || hasEnvRewrites || liveHasBound || !cursorUnserved || (!allowConcurrent && m.TestModeInfo.Concurrent) {
				return false
			}
			if shouldSkipUnbeatableStopForOutsidePause(mockDb, input, own, m) {
				return false
			}
			if livePerson != "" && h.cachedMockPerson(m) != livePerson {
				return false
			}
			if liveHasLogin && !anyFitHasExactLogin([]*models.Mock{m}, liveHLogin) {
				if lr, _ := outsideWriteLoginRank(input, m, n); lr > 0 {
					return false
				}
			}
			if !n.noiseStrict && len(input.body) > 0 && len(input.body) <= maxWordSkeletonBodyBytes && m != nil && m.Spec.HTTPReq != nil {
				ls := getLiveWordSkel()
				if ls.kind != wordSkelKindNone && len(ls.fields) > 0 {
					if sourceELB != nil {
						if sourceELB.hasBetterWordSkeletonCandidate(ctx, mockDb, input, ls, m, wordScoreCache) {
							return false
						}
					} else if elig := wordSkelEligibleForRoute(ctx, mockDb, input, cands); len(elig) > 0 {
						if effSkel, reuseCache := filterLiveWordSkeletonEligible(ls, elig); effSkel != nil {
							var effCache map[*models.Mock]wordSkeletonScore
							if reuseCache {
								effCache = wordScoreCache
							}
							if sc := wordScoreForMock(effSkel, m, effCache); sc.compared > 0 && sc.diffs > 0 {
								return false
							}
						}
					}
				}
			}
			// When field marks are present, a 1-diff own candidate is
			// unbeatable because Exact Door already ruled out 0-diff fits,
			// own beats non-own, and same-test ties use recorded order.
			if !marks.isEmpty() && (!isOwn || diffCount != 1) {
				return false
			}
			if (input.method == "GET" || input.method == "HEAD") && servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
				return false
			}
			if len(cands) <= 16 && metaIx == nil && (testDisableLargeBodyFastPaths.Load() || len(input.body) <= 16*1024) {
				return false
			}
			exactPathOK := cursorKey != "" && (!strings.HasPrefix(cursorKey, "seg:") ||
				(!urlPathHasClockDateOrTime(livePath) && dynIx != nil && len(dynIx.wildBucket(input.method)) == 0))
			if !exactPathOK && livePath != "" {
				if rp, _ := recordedStrictURL(m); rp == livePath {
					exactPathOK = true
				}
			}
			if !exactPathOK {
				return false
			}
			ownerOK := isOwn
			if !ownerOK && dynIx != nil && strings.HasPrefix(cursorKey, "dyn:") && len(dynIx.wildBucket(input.method)) == 0 {
				ownerOK = dynIx.bucketHasNoOwned(strings.TrimPrefix(cursorKey, "dyn:"), own, baseStoreOf(ctx, mockDb))
			} else if !ownerOK && metaIx != nil && metaPK != "" && len(metaIx.wildBucket(input.method)) == 0 {
				ownerOK = metaIx.bucketHasNoOwned(metaPK, own, baseStoreOf(ctx, mockDb))
			}
			if !ownerOK {
				return false
			}
			if m.TestModeInfo.Lifetime != models.LifetimePerTest && !integrations.StartupCutoffOf(mockDb).IsZero() {
				return false
			}
			if !sameDestination(live, recordedDestination(m)) {
				return false
			}
			loginCls, maskedUnk, _, _ := classifyLoginDetail(input, m, n)
			hdrOK := singleFitNoDynamicHeaderRankWorkForMock(input.header, m, n)
			if hdrOK {
				if loginCls == loginSameKnown {
					return true
				}
				if loginCls == loginUnknown && maskedUnk {
					if dynIx != nil && strings.HasPrefix(cursorKey, "dyn:") && len(dynIx.wildBucket(input.method)) == 0 {
						return dynIx.bucketHasNoKnownLogins(strings.TrimPrefix(cursorKey, "dyn:"), n)
					}
					if metaIx != nil && metaPK != "" && len(metaIx.wildBucket(input.method)) == 0 {
						return metaIx.bucketHasNoKnownLogins(metaPK, n)
					}
					if dynIx == nil && (cursorKey == "" || strings.HasPrefix(cursorKey, "pool:")) {
						if sm := h.dynPoolIx.shrinkPoolLoginInfo(mockDb, cands, n); sm != nil {
							return sm.noKnownLogins
						}
					}
				}
				return false
			}
			if loginCls == loginSameKnown && singleFitNoDynamicHeaderRankWorkAllowRenewedLogin(input.header, m, n) {
				if dynIx != nil && strings.HasPrefix(cursorKey, "dyn:") && len(dynIx.wildBucket(input.method)) == 0 {
					return !dynIx.bucketHasExactLoginValue(strings.TrimPrefix(cursorKey, "dyn:"), input.header, n)
				}
				if metaIx != nil && metaPK != "" && len(metaIx.wildBucket(input.method)) == 0 {
					return !metaIx.bucketHasExactLoginValue(metaPK, input.header, n)
				}
				if dynIx == nil && (cursorKey == "" || strings.HasPrefix(cursorKey, "pool:")) {
					if sm := h.dynPoolIx.shrinkPoolLoginInfo(mockDb, cands, n); sm != nil {
						return !sm.hasExactLoginValue(input.header, n)
					}
				}
			}
			return false
		}
		canUnbeatableStop := func(m *models.Mock, isOwn, cursorUnserved bool, diffCount int, sourceELB *equalLeafBucket) bool {
			return canUnbeatableStopCore(m, isOwn, cursorUnserved, diffCount, sourceELB, false)
		}

		// Resolve fixed equal-leaf bucket (always built over the fixed full
		// bucket slice, never a shrinking tail).
		var elb *equalLeafBucket
		if !hasEnvRewrites && len(cands) >= 2 {
			var elbErr error
			if exactELB != nil && cursorKey != "" && cursorKey == exactELBKey {
				elb = exactELB
			} else if dynIx != nil && strings.HasPrefix(cursorKey, "dyn:") {
				pk := strings.TrimPrefix(cursorKey, "dyn:")
				full := dynIx.byMethodPath[pk]
				if len(full) < 2 {
					full = cands
				}
				elb, elbErr = dynIx.equalLeafBucketFor(ctx, pk, full, elbNoise)
			} else if dynIx != nil && strings.HasPrefix(cursorKey, "seg:") {
				elb, elbErr = dynIx.equalLeafBucketFor(ctx, cursorKey, cands, elbNoise)
			} else if metaIx != nil && metaPK != "" {
				full := metaIx.byMethodPath[metaPK]
				if len(full) < 2 {
					full = cands
				}
				elb, elbErr = metaIx.equalLeafBucketFor(ctx, metaPK, full, elbNoise)
			} else if len(cands) > 16 || (!testDisableLargeBodyFastPaths.Load() && len(input.body) > 16*1024) {
				routeCands := filterDynamicRouteCandidates(cands, input.method, livePath, liveQuery, n, hasEnvRewrites)
				if len(routeCands) > 16 || (!testDisableLargeBodyFastPaths.Load() && len(input.body) > 16*1024 && len(routeCands) >= 2) {
					elb, elbErr = buildEqualLeafBucket(ctx, routeCands, nil, elbNoise)
				}
			}
			if elbErr != nil {
				return elbErr
			}
		}

		var seen map[*models.Mock]struct{}
		outsideReadMemo := newOutsideReadPoolMemo(ctx)
		judgedSteps := 0
		bestConcurrentEq := 0
		evalOne := func(m *models.Mock, nonDateEqualLeaves, maxEqual int, cursorUnserved bool, sourceELB *equalLeafBucket) (stopNow bool, err error) {
			if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
				return false, nil
			}
			if integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name) {
				return false, nil
			}
			isOwn := own == nil || own(m)
			if appMadeOwnOnly && !isOwn {
				return false, nil
			}
			if string(m.Spec.HTTPReq.Method) != input.method {
				return false, nil
			}
			if cursorKey == "" && !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
				return false, nil
			}
			if seen == nil {
				seen = make(map[*models.Mock]struct{}, 16)
			}
			if _, dup := seen[m]; dup {
				return false, nil
			}
			seen[m] = struct{}{}

			var diffs []strictField
			var candMarks markedFieldChecker
			candHasMarks := httpMockHasRequestNoise(m) || len(m.Spec.ReqBodyNoise) > 0 ||
				len(marks.callKindNoise) > 0 || !marks.userBody.Empty() ||
				len(marks.userURL) > 0 || len(marks.userHeader) > 0 || len(marks.userHeaderPats) > 0
			if baseOpts.MockReplay && !candHasMarks && (!isOwn || !inputHasDeliveredFake) {
				return false, nil
			}
			if !candHasMarks {
				var hasCached bool
				diffs, hasCached = cachedDiffs[m]
				if !hasCached {
					diffs = strictDiff(ctx, input, live, m, n)
					if cachedDiffs != nil {
						cachedDiffs[m] = diffs
					}
				}
				if len(diffs) == 0 {
					return false, nil
				}
				onlyClockDiffs := true
				for _, f := range diffs {
					if !f.clock {
						onlyClockDiffs = false
						break
					}
				}
				if onlyClockDiffs {
					if outcome != nil {
						outcome.clockRefused = true
					}
					return false, errClockRuleOnlyDiff
				}
			} else {
				var maskedDiffs []strictField
				var hasCached bool
				var mergedLearned map[string][]string
				if len(m.Spec.ReqBodyNoise) > 0 || len(marks.callKindNoise) > 0 {
					mergedLearned = m.Spec.ReqBodyNoise
					if len(marks.callKindNoise) > 0 {
						mergedLearned = mergeMarkSet(mergeMarkSet(nil, m.Spec.ReqBodyNoise), marks.callKindNoise)
					}
					mergedLearned = h.filterLearnedNoiseMapForCandidate(m, mergedLearned, n, getLearnedMarkCtx())
				}
				canUseCache := len(marks.callKindNoise) == 0 && len(mergedLearned) == len(m.Spec.ReqBodyNoise)
				if canUseCache {
					maskedDiffs, hasCached = cachedDiffs[m]
				}
				if !hasCached {
					maskedDiffs = strictDiff(ctx, input, live, mockWithEffectiveReqBodyNoise(m, mergedLearned), n)
					if cachedDiffs != nil && canUseCache {
						cachedDiffs[m] = maskedDiffs
					}
				}
				if len(maskedDiffs) > 0 {
					onlyClockDiffs := true
					hasPatternOrWhy := false
					for _, f := range maskedDiffs {
						if !f.clock {
							onlyClockDiffs = false
							if f.pattern != nil || f.why != "" {
								hasPatternOrWhy = true
							}
						}
					}
					if onlyClockDiffs {
						if outcome != nil {
							outcome.clockRefused = true
						}
						return false, errClockRuleOnlyDiff
					}
					if hasPatternOrWhy {
						return false, nil
					}
				}
				unmaskedDiffs := strictDiff(ctx, input, live, m, unmaskedStrictNoise(n))
				if len(unmaskedDiffs) == 0 {
					if len(maskedDiffs) == 0 {
						// True 0-diff match in a fallback pool.
						cand := dynamicMatchCandidate{mock: m, equalLeaves: nonDateEqualLeaves}
						appCands = append(appCands, cand)
						if sourceELB != nil && claimedELB == nil {
							claimedELB = sourceELB
						}
						return false, nil
					}
					unmaskedDiffs = maskedDiffs
				}
				diffs = unmaskedDiffs
				candMarks = marks.withStrictKnownDiffs(maskedDiffs)
			}
			if outcome != nil {
				if outcome.judged == nil {
					outcome.judged = make(map[*models.Mock]struct{})
				}
				outcome.judged[m] = struct{}{}
			}
			candPin := baseOpts.ClockZonePin.Clone()
			if outsideToInsideClockMismatchWithPin(ctx, input, m, own, mockDb, n, candPin) {
				return false, nil
			}
			judgedSteps++
			opts := baseOpts
			opts.RecordedAt = recordedTimestampOf(m)
			opts.ClockZonePin = candPin
			evalCtx := ctx
			if !isOwn || integrations.MappedToOtherTest(mockDb, m.Name) {
				evalCtx = withoutHTTPDeliveredFakes(ctx)
				opts.IsDeliveredFake = nil
			}
			strictDynamicJudged.Add(1)
			cand, ok := evalCandidateDynamicDiffsWithMarks(evalCtx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings, candMarks)
			if !ok {
				if lf, okLogin := httpLoginRenewalAllowed(mockDb, input, m, diffs, pool); okLogin {
					cand = dynamicMatchCandidate{
						mock:              m,
						loginTokenRenewal: true,
						unclearField:      lf,
						unclearReason:     "renewed login token",
						fields:            []string{lf},
					}
				} else {
					return false, nil
				}
			}
			cand.clockZonePin = candPin
			// A GET/HEAD recording already spent in this replay on another fixed
			// date must not be reused for a second, different date. An exact-served
			// own recording never answers a
			// second date; outside-test / look-alike recordings may only match
			// a near-clock date within 31 days of recAt/now (never 40d+ fixed
			// dates like 15 Nov -> 15 Dec at +31d).
			if isReadReq && !appMadeOwnOnly && liveDateSig != "" && servedTracker != nil {
				if prevSig, okSig := servedTracker.servedDateSigOf(m.Name); okSig && prevSig != "" && prevSig != liveDateSig {
					if (isOwn && !servedTracker.wasServedByLookalike(m.Name)) ||
						cand.hasClockMismatch || !cand.exactTZTimeDiffs ||
						!allTimePairsNearClock(cand, opts.RecordedAt, now, 31*24*time.Hour) {
						return false, nil
					}
				}
			}
			cand.equalLeaves = nonDateEqualLeaves
			cand.equalLeavesScored = sourceELB != nil
			if !cand.hasClockMismatch && requestHasClockDateOrTime(input) &&
				hasEqualNearClockDateAtWrongDistance(input, m, opts.RecordedAt, now, baseOpts, inboundIdx) {
				cand.equalClockDateWrongDist = true
			}
			if !cand.hasNonDateOrTimeDiff && integrations.InBackground(mockDb, m.Name) {
				if _, hasDeclared := mockDb.(integrations.DeclaredSourcesOf); hasDeclared && integrations.DeclaresSources(mockDb) {
					return false, nil
				}
			}
			if appMadeOwnOnly {
				if cand.hasClockMismatch {
					return false, nil
				}
				if prevRepeatRec != nil && prevRepeatDateConflicts(prevRepeatRec, m) {
					return false, nil
				}
			}
			if integrations.BorrowedByChangedCall(mockDb, m.Name, httpChangedVerdictForR1(diffs, cand, candMarks)) {
				return false, nil
			}
			if !cand.anyUnclear && !cand.loginTokenRenewal {
				if !allowHTTPChangedDiffInPhase(ctx, mockDb, input, m, isOwn, diffs, cand, candMarks, false, false, outsideReadMemo) {
					if lf, okLogin := httpLoginRenewalAllowed(mockDb, input, m, diffs, pool); okLogin {
						cand.loginTokenRenewal = true
						if cand.unclearField == "" {
							cand.unclearField = lf
						}
						cand.unclearReason = "renewed login token"
					} else {
						return false, nil
					}
				}
			}
			if cand.anyUnclear {
				multiExactURLWrite := !isReadReq && !cand.unclearInURL && !cand.unclearInPath && !cand.unclearInQuery &&
					hasMultipleExactURLWritesInPool(pool, input)
				// At startup (before the first test), a multi-recording
				// data-carrying write carrying both a moved timestamp and an
				// unclear plain value (such as an unrecorded qty before
				// recorded startup writes) must not consume a recording here;
				// non-consuming second look answers it as the released version does so the
				// recorded startup calls still find their own recordings.
				if integrations.OutsideTestView(mockDb) && !isOutsideCallInGap(mockDb) && !isReadReq && !isHTTPDataFreeWrite(input, m) && multiExactURLWrite && cand.hasTimeDiff {
					return false, nil
				}
				if cand.allUnclearMeasured && !cand.hasClockMismatch && !cand.anyLiveBound && !cand.anyEarlierAnswerUnclear {
					if isOutsideCallInGap(mockDb) && !isHTTPDataFreeWrite(input, m) && (!multiExactURLWrite || responseEchoesNonClockRecordedDiffValue(mockDb, m, diffs)) {
						return false, nil
					}
					if !isOwn && !isReadReq && !allDiffsMarkedAsNoise(diffs, candMarks) && isHTTPDataFreeWrite(input, m) && httpWriteDiffDisallowed(ctx, mockDb, input, m, diffs, false) {
						return false, nil
					}
					appCands = append(appCands, cand)
					if claimedELB == nil && sourceELB != nil {
						claimedELB = sourceELB
					}
					return false, nil
				}
				wordTemplateOK := false
				if !cand.unclearInURL && (!isOwn || integrations.OutsideTestView(mockDb)) {
					if ls := getLiveWordSkel(); ls != nil && len(ls.fields) > 0 {
						// Pass nil cache so pre-cardinality scores never poison
						// wordScoreCache before narrowDynamicCandsByWordSkeleton.
						if ws := wordScoreForMock(ls, m, nil); ws.compared > 0 && ws.diffs == 0 {
							wordTemplateOK = true
						}
					}
				}
				if !isReadReq && !allDiffsMarkedAsNoise(diffs, candMarks) &&
					((!isOwn && isHTTPShapeDataFreeInPool(input, pool) && httpWriteDiffDisallowed(ctx, mockDb, input, m, diffs, true)) ||
						(httpIsLockRenewalWrite(input, m) && httpWriteDiffDisallowed(ctx, mockDb, input, m, diffs, false))) {
					return false, nil
				}
				if !allowHTTPChangedDiffInPhase(ctx, mockDb, input, m, isOwn, diffs, cand, candMarks, wordTemplateOK, multiExactURLWrite, outsideReadMemo) {
					if lf, okLogin := httpLoginRenewalAllowed(mockDb, input, m, diffs, pool); okLogin {
						cand.loginTokenRenewal = true
						if cand.unclearField == "" {
							cand.unclearField = lf
						}
						cand.unclearReason = "renewed login token"
					} else {
						return false, nil
					}
				}
				admittedBareOutsideWrite := !isReadOnlyHTTPInput(input) &&
					integrations.IsOutsideEveryTestRecording(mockDb, m) &&
					isHTTPDataFreeWrite(input, m) && (!cand.hasClockMismatch || httpInputIsLockRenewal(input)) &&
					!httpWriteDiffDisallowedForOutsideBare(ctx, mockDb, input, m, diffs)
				if appMadeOwnOnly && !cand.allUnclearMeasured && !cand.exactTZTimeDiffs && !admittedBareOutsideWrite {
					return false, nil
				}
				if !isReadReq && cand.unclearInPath && !cand.allTimeDiffs && !cand.allUnclearMeasured {
					return false, nil
				}
				if cand.unclearInQuery && !cand.allTimeDiffs && !cand.allUnclearMeasured {
					return false, nil
				}
				if cand.queryCursorDiff {
					if !isOwn || !cursorUnserved || (servedTracker != nil && servedTracker.wasServedInReplay(m.Name)) {
						return false, nil
					}
					if hasQueryParamValMemo(cand.queryCursorParam, cand.queryCursorLiveVal) {
						return false, nil
					}
					if hasCursorExactElsewhere() {
						return false, nil
					}
				}
				if cand.writePathDigitsDiff {
					if !isOwn || !cursorUnserved || (servedTracker != nil && servedTracker.wasServedInReplay(m.Name)) {
						return false, nil
					}
					if hasRoutePathMemo() {
						return false, nil
					}
				} else if cand.pathLongIDExempt && !isReadReq && !cand.allTimeDiffs && !cand.allUnclearMeasured {
					if rp, _ := recordedStrictURL(m); rp != livePath && hasRoutePathMemo() {
						return false, nil
					}
				}
				readNonEntityOK := isReadReq && allDiffsAreNonEntityEphemeralAllowedByRule5(ctx, mockDb, pool, input, m, diffs)
				outsideReadGapOK := isReadReq && (integrations.OutsideTestView(mockDb) || isTrackerAheadStore(mockDb)) && h.outsideDiffsAllowedForReadInGapWithMemo(ctx, mockDb, input, live, m, n, pool, outsideReadMemo)
				soleAPIKeyOK := allDiffsKnownAPIKeyQueryOnly(diffs) && soleAPIKeyRecordedAtRoute(mockDb, pool, input)
				if cand.unclearInURL && !cand.allUnclearMeasured && !cand.allTimeDiffs && !readNonEntityOK &&
					!outsideReadGapOK && !soleAPIKeyOK &&
					integrations.InBackground(mockDb, m.Name) {
					return false, nil
				}
				unclearCands = append(unclearCands, cand)
				if claimedELB == nil && sourceELB != nil {
					claimedELB = sourceELB
				}
				// Fast stop on proposals[0] when either:
				// (a) every unclear leaf is solely "origin index is incomplete", or
				// (b) maxEqual == 0 (no recording shares any non-constant leaf) and
				//     every unclear leaf is a plain opaque token that cannot match
				//     another recording as app-made or clock-moved.
				if judgedSteps == 1 && !cand.queryCursorDiff && cand.unclearReason != dynamicval.ReasonAppStartCollidingValue &&
					(!cand.hasTimeDiff || cand.allTimeDiffsExactTZ) &&
					((baseOpts.IndexIncomplete && cand.allUnclearIndexIncomp && (!cand.hasClockMismatch || maxEqual == 0)) ||
						(maxEqual == 0 && !cand.hasClockMismatch && cand.unclearAllPlainOpaque) ||
						(!marks.isEmpty() && cand.diffCount == 1 && !cand.hasClockMismatch && cand.equalLeaves == maxEqual && !cand.hasOverlapText)) &&
					!cand.anyLiveBound && !cand.anyEarlierAnswerUnclear &&
					canUnbeatableStop(m, isOwn, cursorUnserved, cand.diffCount, sourceELB) &&
					(dynIx == nil || (len(dynIx.wildBucket(input.method)) == 0 && len(dynIx.segCountBucket(input.method, livePath)) <= len(cands))) {
					brokeEarly = true
					return true, nil
				}
				return false, nil
			}
			appCands = append(appCands, cand)
			if sourceELB != nil {
				claimedELB = sourceELB
			}
			if cand.hasClockMismatch || cand.equalClockDateWrongDist || (cand.hasTimeDiff && !cand.allTimeDiffsExactTZ) || cand.workloadClaimDiffs > 0 {
				return false, nil
			}
			if canUnbeatableStop(m, isOwn, cursorUnserved, cand.diffCount, sourceELB) {
				brokeEarly = true
				return true, nil
			}
			// Concurrent recordings of the same test still tie-break by ViewIndex
			// among equal-leaf ties, so keep scanning proposals at the same
			// nonDateEqualLeaves count, but stop before evaluating strictly
			// lower-equal-leaf (e.g. 0-leaf filler) proposals. Guard against
			// pre-maxEqual tie-breakers (datedShortNum, time diffs, pre-window
			// mocks, live date leaves, and marked moved-date effDiff) so
			// ON-vs-OFF choice stays identical.
			if !testDisableLargeBodyFastPaths.Load() && m.TestModeInfo.Concurrent && sourceELB != nil && isOwn && cand.equalLeaves > 0 && cand.diffCount <= 1 &&
				!cand.hasDatedShortNum && !cand.hasTimeDiff &&
				canUnbeatableStopCore(m, isOwn, cursorUnserved, cand.diffCount, sourceELB, true) {
				winStart, winEnd, hasWin := httpActiveRecordedWindow(mockDb)
				if !hasWin || httpMockInRecordedWindow(m, winStart, winEnd) {
					markedDateSafe := marks.isEmpty() || !urlPathHasClockDateOrTime(livePath)
					if markedDateSafe {
						for _, lh := range getLiveLeaves() {
							if lh&equalLeafDateBit != 0 {
								markedDateSafe = false
								break
							}
						}
					}
					if markedDateSafe && cand.equalLeaves > bestConcurrentEq {
						bestConcurrentEq = cand.equalLeaves
					}
				}
			}
			return false, nil
		}

		if elb != nil {
			leaves := getLiveLeaves()
			skippedServed := false
			isCursorUnserved := func(m *models.Mock) bool {
				if !statefulMocks || m.TestModeInfo.Consume != models.ConsumeCursorSaturate {
					return true
				}
				if hasCursor {
					isOwn := own == nil || own(m)
					return cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) == 0
				}
				return !integrations.ExactServing(mockDb) && m.TestModeInfo.Lifetime == models.LifetimePerTest
			}
			isEligible := func(m *models.Mock, requireUnserved bool) bool {
				if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
					return false
				}
				if string(m.Spec.HTTPReq.Method) != input.method {
					return false
				}
				if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
					return false
				}
				if isExcluded != nil && isExcluded(m) {
					return false
				}
				isMarkedRepM := !integrations.OwnedByOpenTest(mockDb, m) &&
					integrations.IsOutsideEveryTestRecording(mockDb, m) &&
					(isReadOnlyOrLookupHTTPInput(input) || isHTTPDataFreeWrite(input, m)) &&
					(len(m.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(m))
				if !isBucketRepeatableRead(ctx) && !isMarkedRepM && dynIx != nil && dynIx.isConsumed(m) {
					return false
				}
				if !isBucketRepeatableRead(ctx) && !isMarkedRepM && (mockSpent(m.Name) || spent(m)) {
					return false
				}
				if integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name) {
					return false
				}
				if appMadeOwnOnly && own != nil && !own(m) {
					return false
				}
				if skipMaskedPath != "" {
					rp, _ := recordedStrictURL(m)
					if strings.TrimPrefix(maskURLNoise(rp, n.url), "/") == skipMaskedPath {
						return false
					}
				}
				if livePersonKnown {
					if cp := h.cachedMockPerson(m); cp != "" && cp != livePerson {
						return false
					}
				}
				if requireUnserved && !isCursorUnserved(m) {
					skippedServed = true
					return false
				}
				return true
			}
			runProposals := func(props []equalLeafProposal, maxEq int, requireUnserved bool) error {
				for pi, prop := range props {
					if bestConcurrentEq > 0 && prop.nonDateEqualLeaves < bestConcurrentEq {
						brokeEarly = true
						break
					}
					if judgedSteps >= maxDynamicJudgeSteps {
						break
					}
					if pi&15 == 0 && ctx.Err() != nil {
						return ctx.Err()
					}
					stop, err := evalOne(prop.mock, prop.nonDateEqualLeaves, maxEq, requireUnserved || isCursorUnserved(prop.mock), elb)
					if err != nil {
						return err
					}
					if stop {
						break
					}
				}
				return nil
			}
			requireUnserved := statefulMocks && hasCursor
			// For large buckets (>64), prefer same-destination and same-known-login
			// proposals first within the 64-step budget so multi-user / multi-host
			// pools never crowd out a later user's or host's recordings.
			if len(cands) > maxDynamicJudgeSteps {
				prefProps, prefMaxEq := elb.propose(ctx, cursorStamp, leaves, func(m *models.Mock) bool {
					if !isEligible(m, requireUnserved) {
						return false
					}
					if !sameDestination(live, recordedDestination(m)) {
						return false
					}
					if liveHasKnownLogin {
						cls, _, _, _ := classifyLoginDetail(input, m, n)
						if cls != loginSameKnown {
							return false
						}
					}
					return true
				}, maxDynamicJudgeSteps)
				if err := runProposals(prefProps, prefMaxEq, requireUnserved); err != nil {
					return err
				}
			}
			hasRightDistApp := func() bool {
				for _, c := range appCands {
					if !c.equalClockDateWrongDist && c.workloadClaimDiffs == 0 {
						return true
					}
				}
				return false
			}
			if !brokeEarly && !hasRightDistApp() && judgedSteps < maxDynamicJudgeSteps {
				rem := maxDynamicJudgeSteps - judgedSteps
				allProps, allMaxEq := elb.propose(ctx, cursorStamp, leaves, func(m *models.Mock) bool {
					if seen != nil {
						if _, dup := seen[m]; dup {
							return false
						}
					}
					return isEligible(m, requireUnserved)
				}, rem)
				if err := runProposals(allProps, allMaxEq, requireUnserved); err != nil {
					return err
				}
			}
			// Continuation when all 64 proposals returned Different (0 app fits,
			// 0 unclear fits): never let the 64-proposal batch cap turn a valid
			// recording further down the bucket into a false refusal. Continue
			// in batches of 64 until a fit is found or free route-fitting
			// candidates in elb are exhausted (respecting ctx.Err()).
			for !brokeEarly && len(appCands) == 0 && len(unclearCands) == 0 && judgedSteps >= maxDynamicJudgeSteps {
				if err := ctx.Err(); err != nil {
					return err
				}
				prevSeen := len(seen)
				judgedSteps = 0
				moreProps, moreMaxEq := elb.propose(ctx, cursorStamp, leaves, func(m *models.Mock) bool {
					if seen != nil {
						if _, dup := seen[m]; dup {
							return false
						}
					}
					return isEligible(m, requireUnserved)
				}, maxDynamicJudgeSteps)
				if len(moreProps) == 0 {
					break
				}
				if err := runProposals(moreProps, moreMaxEq, requireUnserved); err != nil {
					return err
				}
				if len(seen) == prevSeen {
					break
				}
			}
			if len(appCands) == 0 && len(unclearCands) == 0 && skippedServed {
				// Fallback pass over previously served ConsumeCursorSaturate
				// entries (handles saturation cleanly).
				for !brokeEarly && len(appCands) == 0 && len(unclearCands) == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
					prevSeen := len(seen)
					judgedSteps = 0
					satProps, satMaxEq := elb.propose(ctx, 0, leaves, func(m *models.Mock) bool {
						if seen != nil {
							if _, dup := seen[m]; dup {
								return false
							}
						}
						return isEligible(m, false)
					}, maxDynamicJudgeSteps)
					if len(satProps) == 0 {
						break
					}
					if err := runProposals(satProps, satMaxEq, false); err != nil {
						return err
					}
					if judgedSteps < maxDynamicJudgeSteps || len(seen) == prevSeen {
						break
					}
				}
			}
			if elb == exactELB && !brokeEarly && !appMadeOwnOnly {
				// exactELB holds only the open test's own recordings (or exact
				// store index); any eligible candidates in cands outside
				// exactELB (such as start-up / worker / session recordings on
				// the same path, e.g. AWS STS POST / beside own DynamoDB
				// POST /) must still be judged whenever exactELB did not stop
				// early.
				var remCands []*models.Mock
				for _, m := range cands {
					if m == nil {
						continue
					}
					if _, inELB := exactELB.recIndex[m]; inELB {
						continue
					}
					if seen != nil {
						if _, dup := seen[m]; dup {
							continue
						}
					}
					remCands = append(remCands, m)
				}
				if len(remCands) > 0 {
					if len(appCands) == 0 && len(unclearCands) == 0 {
						judgedSteps = 0
					}
					if judgedSteps < maxDynamicJudgeSteps {
						if len(remCands) > 16 && !hasEnvRewrites {
							var remELB *equalLeafBucket
							var remErr error
							if dynIx != nil && strings.HasPrefix(cursorKey, "dyn:") {
								remKey := "rem:" + strings.TrimPrefix(cursorKey, "dyn:")
								remELB, remErr = dynIx.equalLeafBucketFor(ctx, remKey, remCands, n)
							} else {
								remELB, remErr = buildEqualLeafBucket(ctx, remCands, nil, n)
							}
							if remErr != nil {
								return remErr
							}
							if remELB != nil {
								// Reset bestConcurrentEq per ELB because remELB has its own
								// ubiquity table and nonDateEqualLeaves scale.
								bestConcurrentEq = 0
								remSkipped := false
								remEligible := func(m *models.Mock, reqUnserved bool) bool {
									if seen != nil {
										if _, dup := seen[m]; dup {
											return false
										}
									}
									if !isEligible(m, false) {
										return false
									}
									if reqUnserved && !isCursorUnserved(m) {
										remSkipped = true
										return false
									}
									return true
								}
								runRemProposals := func(props []equalLeafProposal, maxEq int, reqUnserved bool) error {
									for pi, prop := range props {
										if bestConcurrentEq > 0 && prop.nonDateEqualLeaves < bestConcurrentEq {
											brokeEarly = true
											break
										}
										if judgedSteps >= maxDynamicJudgeSteps {
											break
										}
										if pi&15 == 0 && ctx.Err() != nil {
											return ctx.Err()
										}
										stop, err := evalOne(prop.mock, prop.nonDateEqualLeaves, maxEq, reqUnserved || isCursorUnserved(prop.mock), remELB)
										if err != nil {
											return err
										}
										if stop {
											break
										}
									}
									return nil
								}
								remBudget := maxDynamicJudgeSteps - judgedSteps
								remProps, remMaxEq := remELB.propose(ctx, cursorStamp, leaves, func(m *models.Mock) bool {
									return remEligible(m, requireUnserved)
								}, remBudget)
								if err := runRemProposals(remProps, remMaxEq, requireUnserved); err != nil {
									return err
								}
								if len(appCands) == 0 && len(unclearCands) == 0 && remSkipped {
									judgedSteps = 0
									satProps, satMaxEq := remELB.propose(ctx, 0, leaves, func(m *models.Mock) bool {
										return remEligible(m, false)
									}, maxDynamicJudgeSteps)
									if err := runRemProposals(satProps, satMaxEq, false); err != nil {
										return err
									}
								}
							}
						} else {
							remSkipped := false
							scanRem := func(reqUnserved bool) error {
								for i, m := range remCands {
									if judgedSteps >= maxDynamicJudgeSteps {
										break
									}
									if i&63 == 0 && ctx.Err() != nil {
										return ctx.Err()
									}
									if seen != nil {
										if _, dup := seen[m]; dup {
											continue
										}
									}
									if !isEligible(m, false) {
										continue
									}
									if reqUnserved && !isCursorUnserved(m) {
										remSkipped = true
										continue
									}
									stop, err := evalOne(m, 0, -1, reqUnserved || isCursorUnserved(m), nil)
									if err != nil {
										return err
									}
									if stop {
										break
									}
								}
								return nil
							}
							if err := scanRem(requireUnserved); err != nil {
								return err
							}
							if len(appCands) == 0 && len(unclearCands) == 0 && remSkipped {
								judgedSteps = 0
								if err := scanRem(false); err != nil {
									return err
								}
							}
						}
					}
				}
			}
			return nil
		}

		// Bounded fallback scan when no equal-leaf bucket applies (single-item
		// bucket, env rewrites, or wildcard route bucket). Continue past 64
		// Different verdicts when 0 fits have been found so a cap never causes
		// a false refusal.
		skippedAny := false
		scanRange := func(slice []*models.Mock, skipServed bool) error {
			for i, m := range slice {
				if judgedSteps >= maxDynamicJudgeSteps && (len(appCands) > 0 || len(unclearCands) > 0) {
					break
				}
				if i&63 == 0 && ctx.Err() != nil {
					return ctx.Err()
				}
				if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
					continue
				}
				if isExcluded != nil && isExcluded(m) {
					continue
				}
				isMarkedRepM2 := !integrations.OwnedByOpenTest(mockDb, m) &&
					integrations.IsOutsideEveryTestRecording(mockDb, m) &&
					(isReadOnlyOrLookupHTTPInput(input) || isHTTPDataFreeWrite(input, m)) &&
					(len(m.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(m))
				if !isBucketRepeatableRead(ctx) && !isMarkedRepM2 && dynIx != nil && dynIx.isConsumed(m) {
					continue
				}
				if !isBucketRepeatableRead(ctx) && !isMarkedRepM2 && (mockSpent(m.Name) || spent(m)) {
					continue
				}
				if skipMaskedPath != "" {
					rp, _ := recordedStrictURL(m)
					if strings.TrimPrefix(maskURLNoise(rp, n.url), "/") == skipMaskedPath {
						continue
					}
				}
				if livePersonKnown {
					if cp := h.cachedMockPerson(m); cp != "" && cp != livePerson {
						continue
					}
				}
				isOwn := own == nil || own(m)
				cursorUnserved := !statefulMocks || m.TestModeInfo.Consume != models.ConsumeCursorSaturate
				if !cursorUnserved {
					if hasCursor {
						cursorUnserved = cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) == 0
					} else {
						cursorUnserved = !integrations.ExactServing(mockDb) && m.TestModeInfo.Lifetime == models.LifetimePerTest
					}
				}
				if skipServed && !cursorUnserved {
					skippedAny = true
					continue
				}
				stop, err := evalOne(m, 0, -1, cursorUnserved, nil)
				if err != nil {
					return err
				}
				if stop {
					break
				}
			}
			return nil
		}
		if err := scanRange(cands, statefulMocks && hasCursor); err != nil {
			return err
		}
		if len(appCands) == 0 && len(unclearCands) == 0 && skippedAny {
			judgedSteps = 0
			if err := scanRange(cands, false); err != nil {
				return err
			}
		}
		return nil
	}

	if dynIx != nil && !hasEnvRewrites && input.url != nil {
		pk, exactBucket := dynIx.exactPathBucket(input.method, livePath, n)
		if len(exactBucket) > 0 {
			if err := evaluateCandidates(exactBucket, "dyn:"+pk, true, ""); err != nil {
				if errors.Is(err, errClockRuleOnlyDiff) {
					return nil, nil, false, nil
				}
				return nil, nil, false, err
			}
		}
		hasOwnExactFit := false
		if len(appCands) > 0 {
			if !urlPathHasClockDateOrTime(livePath) {
				hasOwnExactFit = true
			} else {
				for _, c := range appCands {
					if !c.equalClockDateWrongDist {
						hasOwnExactFit = true
						break
					}
				}
			}
		}
		if !hasOwnExactFit && len(unclearCands) > 0 && !urlPathHasClockDateOrTime(livePath) {
			for _, c := range unclearCands {
				if c.mock == nil || c.hasClockMismatch {
					continue
				}
				if own != nil && !own(c.mock) {
					continue
				}
				if !sameDestination(live, recordedDestination(c.mock)) {
					continue
				}
				if liveHasKnownLogin {
					cls, _, _, _ := classifyLoginDetail(input, c.mock, n)
					if cls == loginOtherKnown {
						continue
					}
				}
				if servedTracker != nil && servedTracker.wasServedInReplay(c.mock.Name) {
					continue
				}
				hasOwnExactFit = true
				break
			}
		}
		if !hasOwnExactFit && !brokeEarly {
			segBucket := filterDynamicRouteCandidates(dynIx.segCountBucket(input.method, livePath), input.method, livePath, liveQuery, n, hasEnvRewrites)
			if len(segBucket) > 0 {
				skipMasked := ""
				if len(exactBucket) > 0 {
					skipMasked = strings.TrimPrefix(maskURLNoise(livePath, n.url), "/")
				}
				hasSegCand := skipMasked == ""
				if !hasSegCand {
					for _, m := range segBucket {
						rp, _ := recordedStrictURL(m)
						if strings.TrimPrefix(maskURLNoise(rp, n.url), "/") != skipMasked {
							hasSegCand = true
							break
						}
					}
				}
				if hasSegCand {
					segKey := dynSegBucketKey(input.method, livePath, liveQuery, n)
					if err := evaluateCandidates(segBucket, segKey, len(pool) > 16, skipMasked); err != nil {
						if errors.Is(err, errClockRuleOnlyDiff) {
							return nil, nil, false, nil
						}
						return nil, nil, false, err
					}
				}
			}
		}
		if !hasOwnExactFit && len(appCands) == 0 && !brokeEarly {
			wildBucket := filterDynamicRouteCandidates(dynIx.wildBucket(input.method), input.method, livePath, liveQuery, n, hasEnvRewrites)
			if len(wildBucket) > 0 {
				if err := evaluateCandidates(wildBucket, "", len(pool) > 16, ""); err != nil {
					if errors.Is(err, errClockRuleOnlyDiff) {
						return nil, nil, false, nil
					}
					return nil, nil, false, err
				}
			}
		}
	} else {
		poolCands := filterDynamicRouteCandidates(pool, input.method, livePath, liveQuery, n, hasEnvRewrites)
		poolKey := ""
		if exactELB != nil && !hasEnvRewrites {
			poolKey = exactELBKey
		}
		if err := evaluateCandidates(poolCands, poolKey, !hasEnvRewrites, ""); err != nil {
			if errors.Is(err, errClockRuleOnlyDiff) {
				return nil, nil, false, nil
			}
			return nil, nil, false, err
		}
	}

	// Prefer app-minted matches over unclear matches; within each class,
	// prefer open test's own recordings before shared/session recordings,
	// and exact-path recordings ahead of differing-path candidates.
	chooseOwn := func(cands []dynamicMatchCandidate) []dynamicMatchCandidate {
		if len(cands) <= 1 {
			return cands
		}
		hadOwned := false
		if own != nil {
			var owned []dynamicMatchCandidate
			var nonOwned []dynamicMatchCandidate
			for _, c := range cands {
				if own(c.mock) {
					owned = append(owned, c)
				} else {
					nonOwned = append(nonOwned, c)
				}
			}
			if len(owned) > 0 {
				// Never let an open test's own recording that only matched by
				// noise-marking a differing non-date/non-unsafe body field
				// beat a non-own recording that literally owns the live body.
				preferNonOwnLiteral := false
				if len(nonOwned) > 0 && len(input.body) > 0 && !n.noiseStrict {
					allOwnIDMarked := true
					for _, oc := range owned {
						if !httpMockNeedsNonDateLearnedBodyMark(oc.mock, input.body, n.userBodyNoiseRaw) {
							allOwnIDMarked = false
							break
						}
					}
					if allOwnIDMarked {
						var literalNonOwn []dynamicMatchCandidate
						for _, nc := range nonOwned {
							if !httpMockNeedsNonDateLearnedBodyMark(nc.mock, input.body, n.userBodyNoiseRaw) {
								literalNonOwn = append(literalNonOwn, nc)
							}
						}
						if len(literalNonOwn) > 0 {
							cands = literalNonOwn
							preferNonOwnLiteral = true
						}
					}
				}
				if !preferNonOwnLiteral {
					cands = owned
					hadOwned = true
				}
			}
		}
		if len(cands) > 1 {
			if winStart, winEnd, hasWin := httpActiveRecordedWindow(mockDb); hasWin {
				hasPreWin := false
				if hadOwned {
					for _, c := range cands {
						if c.mock != nil && !c.mock.Spec.ReqTimestampMock.IsZero() && c.mock.Spec.ReqTimestampMock.Before(winStart) {
							hasPreWin = true
							break
						}
					}
				}
				if !hadOwned || hasPreWin {
					var inWin []dynamicMatchCandidate
					for _, c := range cands {
						if httpMockInRecordedWindow(c.mock, winStart, winEnd) {
							inWin = append(inWin, c)
						}
					}
					if len(inWin) > 0 {
						cands = inWin
					}
				}
			}
		}
		if len(cands) > 1 && livePath != "" {
			skipSamePathForClockDate := false
			if urlPathHasClockDateOrTime(livePath) {
				for _, c := range cands {
					if c.hasTimeDiff && !c.equalClockDateWrongDist {
						skipSamePathForClockDate = true
						break
					}
				}
			}
			if !skipSamePathForClockDate {
				var samePath []dynamicMatchCandidate
				for _, c := range cands {
					if c.mock != nil && c.mock.Spec.HTTPReq != nil {
						if rp, _ := recordedStrictURL(c.mock); rp == livePath {
							samePath = append(samePath, c)
						}
					}
				}
				if len(samePath) > 0 {
					cands = samePath
				}
			}
		}
		return cands
	}

	// Opaque cursor query parameter rule: serve with a notice ONLY when
	// exactly one unused own recording fits; refuse when multiple fit.
	if len(unclearCands) > 0 {
		hasCursorCand := false
		for _, c := range unclearCands {
			if c.queryCursorDiff {
				hasCursorCand = true
				break
			}
		}
		if hasCursorCand {
			var nonCursor, cursorOnly []dynamicMatchCandidate
			for _, c := range unclearCands {
				if c.queryCursorDiff {
					cursorOnly = append(cursorOnly, c)
				} else {
					nonCursor = append(nonCursor, c)
				}
			}
			if len(nonCursor) > 0 {
				unclearCands = nonCursor
			} else if len(cursorOnly) == 1 {
				unclearCands = cursorOnly
			} else {
				unclearCands = nil
			}
		}
	}
	if len(unclearCands) > 1 && slices.ContainsFunc(unclearCands, func(c dynamicMatchCandidate) bool { return c.unclearReason == dynamicval.ReasonAppStartCollidingValue }) {
		unclearCands = nil
	}

	normalizeMixedEqualLeaves := func(cands []dynamicMatchCandidate) {
		if len(cands) <= 1 {
			return
		}
		hasScored, hasUnscored := false, false
		for i := range cands {
			if cands[i].equalLeavesScored {
				hasScored = true
			} else {
				hasUnscored = true
			}
		}
		if !hasScored || !hasUnscored {
			return
		}
		leaves := getLiveLeaves()
		for i := range cands {
			cands[i].equalLeaves = countNonDateEqualLeaves(leaves, extractRecordedEqualLeafHashes(cands[i].mock, elbNoise))
			cands[i].equalLeavesScored = true
		}
	}
	normalizeMixedEqualLeaves(appCands)
	normalizeMixedEqualLeaves(unclearCands)

	narrowWorkloadClaimDiffs := func(cands []dynamicMatchCandidate) []dynamicMatchCandidate {
		if len(cands) <= 1 {
			return cands
		}
		minDiffs := cands[0].workloadClaimDiffs
		for _, c := range cands[1:] {
			if c.workloadClaimDiffs < minDiffs {
				minDiffs = c.workloadClaimDiffs
			}
		}
		var best []dynamicMatchCandidate
		for _, c := range cands {
			if c.workloadClaimDiffs == minDiffs {
				best = append(best, c)
			}
		}
		if len(best) > 0 && len(best) < len(cands) {
			return best
		}
		return cands
	}
	appCands = narrowWorkloadClaimDiffs(appCands)
	unclearCands = narrowWorkloadClaimDiffs(unclearCands)

	if !n.noiseStrict && len(appCands)+len(unclearCands) > 1 && len(input.body) > 0 && len(input.body) <= maxWordSkeletonBodyBytes {
		appCands, unclearCands = narrowDynamicCandsByWordSkeleton(ctx, mockDb, input, live, n, appCands, unclearCands, getLiveWordSkel(), wordScoreCache)
	}

	liveHasLogin := liveHasOutsideLoginHeader(input.header)
	var chosen []dynamicMatchCandidate
	isUnclear := false
	if !marks.isEmpty() {
		chosen, isUnclear = selectOneDoorDynamicCandidates(appCands, unclearCands, own, livePath, mockDb, bindingStore, testStamp, liveHasLogin)
	} else {
		chosen, isUnclear = selectClockPreferredDynamicCandidates(appCands, unclearCands, chooseOwn, liveHasLogin)
		if isUnclear && len(chosen) > 1 {
			minUnclear := chosen[0].unclearCount
			maxEqual := chosen[0].equalLeaves
			for _, c := range chosen[1:] {
				if c.unclearCount < minUnclear ||
					(c.unclearCount == minUnclear && c.equalLeaves > maxEqual) {
					minUnclear = c.unclearCount
					maxEqual = c.equalLeaves
				}
			}
			var best []dynamicMatchCandidate
			for _, c := range chosen {
				if c.unclearCount == minUnclear && c.equalLeaves == maxEqual {
					best = append(best, c)
				}
			}
			if len(best) > 0 {
				chosen = best
			}
		}
	}
	if len(chosen) > 1 {
		var exactDatedNum []dynamicMatchCandidate
		for _, c := range chosen {
			if c.hasDatedShortNum && c.datedShortNumDist == 0 {
				exactDatedNum = append(exactDatedNum, c)
			}
		}
		if len(exactDatedNum) > 0 && len(exactDatedNum) < len(chosen) {
			chosen = exactDatedNum
		}
	}
	if len(chosen) > 1 {
		minWorkloadDiffs := chosen[0].workloadClaimDiffs
		for _, c := range chosen[1:] {
			if c.workloadClaimDiffs < minWorkloadDiffs {
				minWorkloadDiffs = c.workloadClaimDiffs
			}
		}
		var bestWorkload []dynamicMatchCandidate
		for _, c := range chosen {
			if c.workloadClaimDiffs == minWorkloadDiffs {
				bestWorkload = append(bestWorkload, c)
			}
		}
		if len(bestWorkload) > 0 {
			chosen = bestWorkload
		}
	}
	// Look-alike clock recovery (newfirst): when a read call has no exact
	// clock-distance match in the unserved pool (either 0 candidates or every
	// remaining candidate has a clock-distance mismatch) because an earlier
	// out-of-range look-alike call in the same test claimed this recording,
	// recover the open test's own look-alike-claimed recording that fits at
	// exact clock distance rather than stealing another call's mismatched slot.
	allChosenClockMismatch := len(chosen) > 0
	for _, c := range chosen {
		if !c.hasClockMismatch {
			allChosenClockMismatch = false
			break
		}
	}
	// Only recover non-lookalike consumed mocks on allChosenClockMismatch when
	// record and replay run in different time zones (e.g. IST->UTC immediate
	// today-first Call 2); in the same zone Date Rule V3 must consume the
	// remaining unused recording instead of re-serving a consumed one.
	crossZoneMismatchRecover := false
	if allChosenClockMismatch {
		_, nowOff := now.Zone()
		for _, c := range chosen {
			if c.mock == nil {
				continue
			}
			if rt := recordedTimestampOf(c.mock); !rt.IsZero() {
				_, recOff := rt.Zone()
				if recOff != nowOff {
					crossZoneMismatchRecover = true
					break
				}
			}
		}
	}
	if !appMadeOwnOnly && (len(chosen) == 0 || allChosenClockMismatch) {
		var recPool []*models.Mock
		if bindingStore != nil && testStamp != 0 {
			if consumed, oneView := integrations.ConsumedInCallView(mockDb); oneView {
				for _, cm := range FilterHTTPMocks(consumed) {
					if cm != nil && (crossZoneMismatchRecover || bindingStore.wasLookalikeClaim(testStamp, cm.Name)) {
						recPool = append(recPool, cm)
					}
				}
			}
		}
		if servedTracker != nil {
			for _, pm := range pool {
				if pm == nil {
					continue
				}
				if servedTracker.wasServedByLookalike(pm.Name) && (bindingStore == nil || testStamp == 0 || bindingStore.wasLookalikeClaim(testStamp, pm.Name)) {
					recPool = append(recPool, pm)
				} else if crossZoneMismatchRecover && servedTracker.wasServedInReplay(pm.Name) {
					recPool = append(recPool, pm)
				}
			}
		}
		var recoveredMock *models.Mock
		var recoveredCand dynamicMatchCandidate
		var seenRec map[*models.Mock]struct{}
		for _, cm := range recPool {
			if cm == nil || cm.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(cm) || hasVariables(cm) || models.IsMessageDelivery(cm) {
				continue
			}
			if seenRec != nil {
				if _, dup := seenRec[cm]; dup {
					continue
				}
			} else {
				seenRec = make(map[*models.Mock]struct{}, len(recPool))
			}
			seenRec[cm] = struct{}{}
			if own != nil && !own(cm) {
				continue
			}
			if string(cm.Spec.HTTPReq.Method) != input.method {
				continue
			}
			if !sameDestination(live, recordedDestination(cm)) {
				continue
			}
			if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, cm, n) {
				continue
			}
			diffs := strictDiff(ctx, input, live, cm, n)
			if len(diffs) == 0 {
				continue
			}
			onlyClock := true
			for _, f := range diffs {
				if !f.clock {
					onlyClock = false
					break
				}
			}
			if onlyClock {
				continue
			}
			opts := baseOpts
			opts.RecordedAt = recordedTimestampOf(cm)
			opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
			cmCand, ok := evalCandidateDynamicDiffsWithMarks(ctx, input, livePath, liveRawQuery, liveQuery, cm, n, diffs, opts, bindings, marks)
			if !ok || cmCand.hasClockMismatch || !cmCand.exactTZTimeDiffs || len(cmCand.timePairs) == 0 || cmCand.hasNonDateOrTimeDiff {
				continue
			}
			if recoveredMock == nil || recordedBefore(cm, recoveredMock) {
				recoveredMock = cm
				recoveredCand = cmCand
			}
		}
		if recoveredMock != nil {
			if !isReadReq || !httpFinalMayServe(ctx, mockDb, input, recoveredMock, pool) {
				// For a write, never re-serve a consumed recording and never
				// fall through to a wrong-clock-distance recording (refuse).
				return nil, nil, false, nil
			}
			out, respErr := withResponse(recoveredMock)
			if respErr != nil || out == nil {
				return nil, nil, false, respErr
			}
			baseOpts.ClockZonePin.CommitFrom(recoveredCand.clockZonePin)
			if len(recoveredCand.pairs) > 0 {
				out, _ = applyDynamicEchoes(h.Logger, out, recoveredCand.pairs)
			}
			if bindingStore != nil {
				if len(recoveredCand.pairs) > 0 {
					bindingStore.record(testStamp, recoveredCand.pairs)
				}
				lk, hasLK := liveCallRepeatKey(input, live)
				bindingStore.recordLookalikeAnswer(testStamp, recoveredMock.Name, lk, hasLK, recoveredMock, out, recoveredCand.pairs)
				bindingStore.recordLiveServedRead(testStamp, input, live, recoveredMock, out, recoveredCand.pairs, false, now)
			}
			return out, nil, false, nil
		}
	}
	if len(chosen) == 0 {
		skipOutsidePauseForLearn := len(input.body) > 0 &&
			n.noiseEngine != nil && n.noiseEngine.DetectionEnabled() && !n.noiseEngine.StrictEnabled() &&
			resolveHTTPLearnScope(ctx, mockDb) == mocknoise.ScopePresentPause
		if !appMadeOwnOnly && !skipOutsidePauseForLearn {
			if pAct, pPicked, handled := h.decideHTTPOutsidePauseForStrict(ctx, input, live, pool, own, mockDb, n, nil); handled {
				if pAct == integrations.OutsidePauseRefuse {
					if outcome != nil {
						outcome.outsidePauseRefused = true
					}
					return nil, nil, false, nil
				}
				if pAct == integrations.OutsidePauseServe && pPicked != nil {
					if giantDefer != nil {
						topExactLogin := !giantDefer.wantExactLogin || anyFitHasExactLogin([]*models.Mock{pPicked}, giantDefer.liveH)
						topDateRank := uint8(dynamicval.DateZoneRankKnownZone)
						if giantDefer.wantKnownZone {
							topDateRank = h.httpMockDateZoneRank(ctx, mockDb, input, live, pPicked, n, giantDefer.now)
						}
						if !topExactLogin || topDateRank > dynamicval.DateZoneRankKnownZone {
							outsidePauseClaimsFor(mockDb).unreserve(pPicked.Name)
							giantDefer.consider(pPicked, true, topExactLogin, topDateRank)
							return nil, nil, false, nil
						}
					}
					wasUsedBeforeClaim := integrations.IsRecordingUsed(mockDb, pPicked)
					sv, claimed, cErr := h.claim(ctx, pPicked, mockDb, nil, nil)
					if cErr != nil {
						outsidePauseClaimsFor(mockDb).unreserve(pPicked.Name)
						return nil, nil, false, cErr
					}
					if !claimed {
						outsidePauseClaimsFor(mockDb).unreserve(pPicked.Name)
						if wasUsedBeforeClaim {
							if outcome != nil {
								outcome.outsidePauseRefused = true
							}
							return nil, nil, false, nil
						}
						return nil, nil, true, nil
					}
					if servedTracker != nil {
						servedTracker.recordServedByLookalikeWithDateSig(pPicked.Name, liveDateSig)
						servedTracker.recordWordClaim(ctx, mockDb, input, pPicked)
					}
					if bindingStore != nil && testStamp != 0 && sv != nil && (isReadOnlyHTTPInput(input) || !isOutsideCallInGap(mockDb) || isHTTPDataFreeWrite(input, pPicked)) {
						lk, hasLK := liveCallRepeatKey(input, live)
						bindingStore.recordLookalikeAnswer(testStamp, pPicked.Name, lk, hasLK, pPicked, sv, nil)
					}
					return sv, nil, false, nil
				}
			}
		}
		return nil, nil, false, nil
	}

	// Known recorded value rule (reads and writes):
	//  - For GET/HEAD: when an exact literal recording exists elsewhere in the
	//    set, never answer via another recording's look-alike match UNLESS the
	//    open test has an unused own recording differing solely in date/time
	//    values that moved with the clock (e.g. yesterday moved 1 day later to
	//    equal another test's recorded today), or every candidate matches the
	//    exact local/UTC clock distance for a non-inbound clock value.
	//  - For writes: app-made-by-type differences (UUID, timestamp, measured)
	//    may still take the next unused own recording; Unclear look-alike
	//    matches must never answer a known recorded write with another recording.
	isRead := input.method == "GET" || input.method == "HEAD"
	allOwnMovedTime := len(chosen) > 0
	allExactMovedNonInbound := len(chosen) > 0
	allMarkedExcuse := len(chosen) > 0
	allOwnDateOnly := len(chosen) > 0
	for _, c := range chosen {
		if !c.allTimeDiffs || c.hasClockMismatch || (own != nil && !own(c.mock)) {
			allOwnMovedTime = false
		}
		if !c.exactTZTimeDiffs || c.hasClockMismatch || hasAnyKnownDateOrTimeLiveVal(baseOpts, inboundIdx, c.liveVals) {
			allExactMovedNonInbound = false
		}
		if !c.hasMarkedNoiseExcuse {
			allMarkedExcuse = false
		}
		if c.hasNonDateOrTimeDiff || len(c.liveVals) == 0 || (own != nil && !own(c.mock)) || hasAnyKnownDateOrTimeLiveVal(baseOpts, inboundIdx, c.liveVals) {
			allOwnDateOnly = false
		} else {
			for i, lv := range c.liveVals {
				if i >= len(c.recVals) || !isDateOrTimestampLikePair(c.recVals[i], lv) {
					allOwnDateOnly = false
					break
				}
			}
		}
	}
	ownDatePeriodRollover := false
	if allOwnDateOnly && !allOwnMovedTime && bindingStore != nil && testStamp != 0 {
		sieve := newStrictSieve(input, n)
		ownDatePeriodRollover = h.hasConsumedExactMatch(ctx, input, live, mockDb, sieve, n, func(cm *models.Mock) bool {
			return hasHTTPResponseOrSpilled(cm) && bindingStore.wasLookalikeClaim(testStamp, cm.Name)
		})
	}
	exactN := n
	if !n.noiseStrict {
		exactN = unmaskedStrictNoise(n)
	}
	allMeasured := len(chosen) > 0
	for _, c := range chosen {
		if !c.allUnclearMeasured {
			allMeasured = false
			break
		}
	}
	if allMarkedExcuse && !baseOpts.MockReplay && !isBucketNarrowed(ctx) {
		anyOwnMarked := false
		excl := make(map[string]struct{}, len(chosen))
		for _, c := range chosen {
			if c.mock != nil {
				if own != nil && own(c.mock) {
					anyOwnMarked = true
				}
				if c.mock.Name != "" {
					excl[c.mock.Name] = struct{}{}
				}
			}
		}
		if !anyOwnMarked && h.hasOtherUnmarkedSameShapeFitInSet(ctx, input, live, mockDb, n, excl) {
			if outcome != nil {
				outcome.exactElsewhere = true
			}
			return nil, nil, false, nil
		}
	}
	if isRead {
		if !isBucketRepeatableRead(ctx) && !isBucketNarrowed(ctx) && !allMeasured && !allOwnMovedTime && !allExactMovedNonInbound && !allMarkedExcuse && !ownDatePeriodRollover {
			exactElsewhere := false
			if allOwnDateOnly && len(chosen) > 0 && chosen[0].mock != nil {
				exactElsewhere = h.hasEligibleExactCallElsewhereInSet(ctx, input, live, mockDb, exactN, chosen[0].mock)
			} else {
				exactElsewhere = h.hasExactCallElsewhereInSet(ctx, input, live, mockDb, exactN)
			}
			if exactElsewhere {
				if outcome != nil {
					outcome.exactElsewhere = true
				}
				return nil, nil, false, nil
			}
		}
	} else if isUnclear {
		if !isBucketNarrowed(ctx) && !allMeasured && !allOwnMovedTime && !allExactMovedNonInbound && !allMarkedExcuse && !ownDatePeriodRollover && h.hasExactCallElsewhereInSet(ctx, input, live, mockDb, exactN) {
			if outcome != nil {
				outcome.exactElsewhere = true
			}
			return nil, nil, false, nil
		}
	}

	// A pair already remembered in this test (recorded -> live) wins over
	// recorded order so follow-up calls reuse their bound recording.
	maxBound := 0
	for _, c := range chosen {
		if c.boundHits > maxBound {
			maxBound = c.boundHits
		}
	}
	if maxBound > 0 {
		var boundChosen []dynamicMatchCandidate
		for _, c := range chosen {
			if c.boundHits == maxBound {
				boundChosen = append(boundChosen, c)
			}
		}
		if len(boundChosen) > 0 {
			chosen = boundChosen
		}
	}

	ctx = withHTTPMayServeStateFromStrictNoise(ctx, mockDb, input, n)
	candByMock := make(map[*models.Mock]dynamicMatchCandidate, len(chosen))
	fits := make([]*models.Mock, 0, len(chosen))
	for _, c := range chosen {
		candByMock[c.mock] = c
		fits = append(fits, c.mock)
	}

	var minRedactedSlots int
	fits, minRedactedSlots = preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if minRedactedSlots > 0 && ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
		return nil, nil, false, errAmbiguousRedactedURL
	}
	fits, outsidePins := filterOutsideToInsideClockFitsWithPins(ctx, input, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	allFitsBeforeLoginWall := fits
	fits, _, _ = h.filterLoginWallFits(ctx, input, live, fits, own, mockDb, n)
	if len(fits) == 0 && own != nil && len(allFitsBeforeLoginWall) > 0 {
		if nonOwnSame := h.filterSameLoginNonOwnFits(ctx, input, live, allFitsBeforeLoginWall, own, mockDb, n); len(nonOwnSame) > 0 {
			fits, _, _ = h.filterLoginWallFits(ctx, input, live, nonOwnSame, own, mockDb, n)
		}
	}
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	if provenswitch.On() && h.isHTTPOutsideTestAnyMode(mockDb, baseStoreOf(ctx, mockDb)) && isNarrowOutsideHTTPWrite(input) {
		liveH := buildLiveHeaderLower(input.header)
		if len(liveH) > 0 {
			g := h.newOutsideWriteReadableLoginGuard(input, live, mockDb, n, pool, liveH, nil, nil)
			kept := make([]*models.Mock, 0, len(fits))
			for _, fm := range fits {
				if fm == nil {
					continue
				}
				if lr, _ := outsideWriteLoginRank(input, fm, n); lr >= 2 && g.blocksDiffReadable(fm) {
					continue
				}
				kept = append(kept, fm)
			}
			fits = kept
			if len(fits) == 0 {
				return nil, nil, false, nil
			}
		}
	}

	fits, rollbackHeader, emitHeaderNotice := h.rankFitsWithLoginPolicy(input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}
	if liveHasLogin && len(fits) > 1 {
		// Deferred from selectClockPreferredDynamicCandidates /
		// selectOneDoorDynamicCandidates so login filtering and ranking run
		// strictly before known-zone date narrowing.
		exactTZByMock := make(map[*models.Mock]bool, len(chosen))
		for _, c := range chosen {
			if !c.hasTimeDiff || c.allTimeDiffsExactTZ {
				exactTZByMock[c.mock] = true
			}
		}
		var exactFits []*models.Mock
		for _, fm := range fits {
			if exactTZByMock[fm] {
				exactFits = append(exactFits, fm)
			}
		}
		if len(exactFits) > 0 && len(exactFits) < len(fits) {
			fits = exactFits
		}
	}
	if !n.noiseStrict && len(fits) > 1 && len(input.body) > 0 && len(input.body) <= maxWordSkeletonBodyBytes {
		fits = narrowFitsByWordSkeleton(ctx, mockDb, input, live, n, fits, getLiveWordSkel(), wordScoreCache)
	}
	if !isUnclear && len(fits) > 1 {
		// Identity equality (non-clock fields all equal, then highest
		// equalLeaves) MUST rank before unserved preference so an unserved
		// neighbor UUID never steals a call from a served recording of the
		// caller's own UUID. Skip clockOnlyFits when measured-count candidates
		// are present so an accidental equal count never jumps recorded order.
		anyMeasured := false
		for _, m := range fits {
			if m != nil && candByMock[m].allUnclearMeasured {
				anyMeasured = true
				break
			}
		}
		if !anyMeasured {
			var clockOnlyFits []*models.Mock
			for _, m := range fits {
				if m != nil && !candByMock[m].hasNonDateOrTimeDiff {
					clockOnlyFits = append(clockOnlyFits, m)
				}
			}
			if len(clockOnlyFits) > 0 && len(clockOnlyFits) < len(fits) {
				fits = clockOnlyFits
			}
		}
		if len(fits) > 1 {
			maxEqual := candByMock[fits[0]].equalLeaves
			for _, m := range fits[1:] {
				if c := candByMock[m]; c.equalLeaves > maxEqual {
					maxEqual = c.equalLeaves
				}
			}
			if maxEqual > 0 {
				var bestEq []*models.Mock
				for _, m := range fits {
					if candByMock[m].equalLeaves == maxEqual {
						bestEq = append(bestEq, m)
					}
				}
				if len(bestEq) > 0 {
					fits = bestEq
				}
			}
		}
		if len(fits) > 1 {
			// Among equally-exact fits that passed login/host ranking, an
			// unserved recording takes precedence over one already served in
			// this replay (so fixed consecutive dates asked in order outside a
			// test each take their own unserved recording).
			var unservedFits []*models.Mock
			for _, m := range fits {
				if m == nil {
					continue
				}
				if !integrations.IsRecordingUsed(mockDb, m) && (servedTracker == nil || !servedTracker.wasServedInReplay(m.Name)) {
					unservedFits = append(unservedFits, m)
				}
			}
			if len(unservedFits) > 0 && len(unservedFits) < len(fits) {
				fits = unservedFits
			}
		}
	}

	if len(fits) > 1 {
		// When all open-test own rows are exhausted and a fitting noise-marked
		// outside recording is present for a read/lookup or bare-receipt write,
		// prefer the marked outside recording over unmarked outside lookalikes
		// so unmarked rows are never leaked (applies to both unclear and clean
		// dynamic candidates).
		hasOwnFit := false
		var markedOutsideFits []*models.Mock
		for _, m := range fits {
			if m == nil {
				continue
			}
			if own != nil && own(m) {
				hasOwnFit = true
				break
			}
			if (len(m.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(m)) &&
				integrations.IsOutsideEveryTestRecording(mockDb, m) &&
				(isReadOnlyOrLookupHTTPInput(input) || isHTTPDataFreeWrite(input, m)) {
				markedOutsideFits = append(markedOutsideFits, m)
			}
		}
		if !hasOwnFit && len(markedOutsideFits) > 0 && len(markedOutsideFits) < len(fits) {
			fits = markedOutsideFits
		}
	}

	if giantDefer != nil && len(fits) > 0 {
		// Decide top-tier (exact non-clock identity + exact-login when live has
		// login + known-zone rank 0 when live has clock date/time) ONLY on the
		// single chunk winner fits[0] so non-matching recordings incur zero
		// httpMockDateZoneRank calls.
		topClockOnly := !candByMock[fits[0]].hasNonDateOrTimeDiff
		topExactLogin := !giantDefer.wantExactLogin || anyFitHasExactLogin(fits[:1], giantDefer.liveH)
		topDateRank := uint8(dynamicval.DateZoneRankKnownZone)
		if giantDefer.wantKnownZone {
			topDateRank = h.httpMockDateZoneRank(ctx, mockDb, input, live, fits[0], n, giantDefer.now)
		}
		if !topClockOnly || !topExactLogin || topDateRank > dynamicval.DateZoneRankKnownZone {
			if rollbackHeader != nil {
				rollbackHeader()
			}
			giantDefer.consider(fits[0], topClockOnly, topExactLogin, topDateRank)
			return nil, nil, false, nil
		}
	}

	// For stateful ConsumeCursorSaturate sequences, partition by winning
	// (destination, login-header) group just like strictServeFits so two
	// users sharing a path/body never steal each other's cursors.
	var (
		picked *models.Mock
		commit func()
	)
	outsidePausePicked := false
	if !appMadeOwnOnly && !isBucketRepeatableRead(ctx) && h.shouldEnforceHTTPOutsidePauseInStrict(mockDb, input, own, fits, pool) {
		if pAct, pPicked, handled := h.decideHTTPOutsidePauseForStrict(ctx, input, live, pool, own, mockDb, n, fits); handled {
			if pAct == integrations.OutsidePauseRefuse {
				// Never refuse when the open test has its own unused recording
				// sitting in unclearCands (e.g. a low-entropy UUID own bare write
				// alongside 40 later-pause outside writes in appCands).
				var ownUnclear []*models.Mock
				if !isUnclear && own != nil && len(unclearCands) > 0 {
					for _, uc := range unclearCands {
						if uc.mock != nil && own(uc.mock) && !integrations.IsRecordingUsed(mockDb, uc.mock) {
							ownUnclear = append(ownUnclear, uc.mock)
						}
					}
				}
				if len(ownUnclear) > 0 {
					fits = ownUnclear
				} else {
					if rollbackHeader != nil {
						rollbackHeader()
					}
					if outcome != nil {
						outcome.outsidePauseRefused = true
					}
					return nil, nil, false, nil
				}
			}
			if pAct == integrations.OutsidePauseServe && pPicked != nil {
				picked = pPicked
				outsidePausePicked = true
				pName := pPicked.Name
				pClaims := outsidePauseClaimsFor(mockDb)
				defer func() {
					if served == nil {
						pClaims.unreserve(pName)
					}
				}()
			}
		}
	}
	var maskedBodySignIn bool
	for mayServeAttempt := 0; mayServeAttempt < 2; mayServeAttempt++ {
		maskedBodySignIn = !outsidePausePicked && h.isMaskedBodySignInIndistinguishable(input, fits)
		if outsidePausePicked {
			// Selected deterministically by DecideOutsideChangedCall or login renewal.
		} else if maskedBodySignIn {
			ordered := earliestRecordedSameDest(live, fits)
			earliest := ordered[0]
			sameBody := filterSameRecordedBody(ordered, earliest)
			if len(sameBody) > 1 && statefulMocks && earliest.TestModeInfo.Consume == models.ConsumeCursorSaturate {
				targetBody := recordedBody(earliest.Spec.HTTPReq)
				member := func(m *models.Mock) bool {
					if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
						return false
					}
					if !sameDestination(recordedDestination(m), recordedDestination(earliest)) {
						return false
					}
					if !bytes.Equal(recordedBody(m.Spec.HTTPReq), targetBody) {
						return false
					}
					_, ok := candByMock[m]
					return ok
				}
				picked, commit, answered = h.strictCursorPickURL(sameBody, own, mockDb, statefulMocks, n.url, member)
				maskedBodySignIn = false
			} else {
				picked = earliest
			}
		} else {
			chosenRef := fits[0]
			chosenDest := recordedDestination(chosenRef)
			chosenPerson := h.cachedMockPerson(chosenRef)
			if statefulMocks && len(fits) > 1 && chosenRef.TestModeInfo.Consume == models.ConsumeCursorSaturate {
				sameGroup := make([]*models.Mock, 0, len(fits))
				for _, m := range fits {
					if sameDestination(recordedDestination(m), chosenDest) &&
						sameLoginHeaderValues(m, chosenRef, n) &&
						h.cachedMockPerson(m) == chosenPerson {
						sameGroup = append(sameGroup, m)
					}
				}
				if len(sameGroup) > 0 {
					fits = sameGroup
				}
			}
			if len(fits) > 1 && hasBodyNoiseMarksInFits(fits, n) {
				anyOverlap := false
				for _, fm := range fits {
					if c, okC := candByMock[fm]; okC && c.hasOverlapText {
						anyOverlap = true
						break
					}
				}
				if anyOverlap {
					fits = preferHigherTextOverlapInTopTier(ctx, mockDb, input, live, fits, own, n)
				}
			}

			member := func(m *models.Mock) bool {
				if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
					return false
				}
				if !sameDestination(recordedDestination(m), chosenDest) || !sameLoginHeaderValues(m, chosenRef, n) {
					return false
				}
				if h.cachedMockPerson(m) != chosenPerson {
					return false
				}
				if _, ok := candByMock[m]; ok {
					return true
				}
				if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
					return false
				}
				candMarks := marks
				diffMock := m
				if len(m.Spec.ReqBodyNoise) > 0 || len(marks.callKindNoise) > 0 {
					lctx := getLearnedMarkCtx()
					if len(m.Spec.ReqBodyNoise) > 0 {
						effMockNoise := h.filterLearnedNoiseMapForCandidate(m, m.Spec.ReqBodyNoise, n, lctx)
						diffMock = mockWithEffectiveReqBodyNoise(m, effMockNoise)
					}
					if len(marks.callKindNoise) > 0 {
						candMarks.callKindNoise = h.filterLearnedNoiseMapForCandidate(m, marks.callKindNoise, n, lctx)
					}
				}
				diffs := strictDiff(ctx, input, live, diffMock, n)
				if len(diffs) == 0 {
					return false
				}
				opts := baseOpts
				opts.RecordedAt = recordedTimestampOf(m)
				opts.ClockZonePin = baseOpts.ClockZonePin.Clone()
				c, ok := evalCandidateDynamicDiffsWithMarks(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings, candMarks)
				return ok && c.anyUnclear == isUnclear && httpFinalMayServe(ctx, mockDb, input, m, pool)
			}

			isMarkedOutsideRepeatable := chosenRef != nil &&
				(own == nil || !own(chosenRef)) &&
				!integrations.OwnedByOpenTest(mockDb, chosenRef) &&
				integrations.IsOutsideEveryTestRecording(mockDb, chosenRef) &&
				(isReadOnlyOrLookupHTTPInput(input) || isHTTPDataFreeWrite(input, chosenRef)) &&
				(len(chosenRef.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(chosenRef))
			picked, commit, answered = h.strictCursorPickURL(fits, own, mockDb, statefulMocks && !isMarkedOutsideRepeatable, n.url, member)
		}
		if answered != nil {
			break
		}
		if picked != nil && httpFinalMayServe(ctx, mockDb, input, picked, pool) {
			break
		}
		if mayServeAttempt == 0 {
			fits = filterHTTPMayServeCandidates(ctx, mockDb, input, fits, pool)
			if len(fits) == 0 {
				if rollbackHeader != nil {
					rollbackHeader()
				}
				return nil, nil, false, nil
			}
			picked, commit, answered, outsidePausePicked = nil, nil, nil, false
			continue
		}
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}

	if ledgerKey, isCrossUnseen := h.oneLoginCICrossServeKey(ctx, input, live, picked, own, mockDb, n); isCrossUnseen {
		if tr := h.oneLoginCITrackerFor(mockDb); tr != nil {
			if !tr.tryClaimForLiveLogin(ledgerKey, picked.Name, isReadOnlyHTTPMock(picked)) {
				if rollbackHeader != nil {
					rollbackHeader()
				}
				return nil, nil, true, nil
			}
			tr.keepForOwnLogin(picked)
		}
		if dbUsed := integrations.ServingIn(ctx, mockDb); dbUsed != nil {
			_ = dbUsed.MarkMockAsUsed(*picked)
		}
		served, respErr := withResponse(picked)
		if respErr != nil {
			if rollbackHeader != nil {
				rollbackHeader()
			}
			return nil, nil, false, respErr
		}
		if emitHeaderNotice != nil {
			emitHeaderNotice(served)
		} else {
			emitOneLoginCINoticeOnce(h.Logger, h.headerPreferencePairsFor(mockDb), input, served, n)
		}
		return served, nil, false, nil
	}
	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) &&
		(maskedBodySignIn || (isReadOnlyHTTPMock(picked) && !mockHasDifferingLoginHeader(input, picked, n))) {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
		if pickedCand, okCand := candByMock[picked]; okCand && len(pickedCand.pairs) > 0 {
			claimCtx = context.WithValue(claimCtx, idVariedKey{}, true)
		}
	}
	var genBefore uint64
	var hasGenBefore bool
	if dynIx != nil && !integrations.ExactServing(mockDb) {
		genBefore, hasGenBefore = integrations.StagingGenerationOf(mockDb, models.HTTP)
	}
	var claimNoise map[string][]string
	var excAbsentForNoise []models.ExcusedAbsentHeader
	outsideCall := isOutsideOpenTestForNoiseLearn(ctx, mockDb)
	if n.noiseEngine != nil && n.noiseEngine.DetectionEnabled() && !n.noiseEngine.StrictEnabled() &&
		(n.absentNames != nil || !n.effectiveAbsentBucket(ctx).Empty()) {
		excAbsentForNoise = excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx))
	}
	pickedBodyOversizedOrSkipped := len(input.body) > maxNoiseDetectBodyBytes ||
		len(recordedBody(picked.Spec.HTTPReq)) > maxNoiseDetectBodyBytes ||
		isMockBodySkipped(picked, baseOpts.SkippedBodies)
	if pickedBodyOversizedOrSkipped && n.noiseEngine != nil && n.noiseEngine.DetectionEnabled() && !n.noiseEngine.StrictEnabled() {
		h.emitSkippedBodyLearnNoticeOnce(mockDb, input, 1)
	}
	canPersistAppMadeNoise := n.noiseEngine != nil && n.noiseEngine.DetectionEnabled() && !n.noiseEngine.StrictEnabled() &&
		len(excAbsentForNoise) == 0 && !baseOpts.IndexIncomplete && !pickedBodyOversizedOrSkipped &&
		!outsideCall && !isHTTPBeforeFirstTest(mockDb) && !integrations.LearnEnded(mockDb)
	canPersistNoise := canPersistAppMadeNoise &&
		!outsideCall && own != nil && own(picked) && !picked.TestModeInfo.Concurrent &&
		!integrations.InBackground(mockDb, picked.Name) &&
		!hasHeaderFallbackDiff(input, live, picked, n)
	var appMadeLearned map[string][]string
	if pickedCand, okCand := candByMock[picked]; okCand && canPersistAppMadeNoise {
		if d := strictNoiseDetectServedDynamicBody(ctx, input, live, picked, n, baseOpts, pickedCand); len(d) > 0 {
			appMadeLearned = d
			claimNoise = mergeReqBodyNoise(claimNoise, d)
		}
	}
	if pickedCand, okCand := candByMock[picked]; okCand && pickedCand.hasMarkedNoiseExcuse && len(marks.callKindNoise) > 0 && canPersistNoise {
		excused := make(map[string]struct{}, len(pickedCand.fields)*3)
		for _, f := range pickedCand.fields {
			if !strings.HasPrefix(f, "body.") {
				continue
			}
			bare := strings.TrimPrefix(f, "body.")
			legacy := collapseClockArrayIndices(bare)
			excused[bare] = struct{}{}
			excused[legacy] = struct{}{}
		}
		kn := newStrictKnown(picked, n, nil)
		for k, kVals := range marks.callKindNoise {
			if !strings.HasPrefix(k, "body.") || len(kVals) > 0 {
				continue
			}
			bare := strings.TrimPrefix(k, "body.")
			legacy := collapseClockArrayIndices(bare)
			if _, used := excused[bare]; !used {
				if _, usedLegacy := excused[legacy]; !usedLegacy {
					continue
				}
			}
			if isNoiseLearnBlockedKey(bare) || isNoiseLearnBlockedKey(legacy) {
				continue
			}
			if pats, ok := n.body.Patterns(bare); ok && len(pats) > 0 {
				continue
			}
			if pats, ok := n.body.Patterns(legacy); ok && len(pats) > 0 {
				continue
			}
			if kn.noiseBarred("body."+bare) || kn.noiseBarred("body."+legacy) {
				continue
			}
			fullKey := "body." + legacy
			if _, exists := picked.Spec.ReqBodyNoise[fullKey]; exists {
				continue
			}
			if _, exists := picked.Spec.ReqBodyNoise[legacy]; exists {
				continue
			}
			if _, exists := picked.Spec.ReqBodyNoise[bare]; exists {
				continue
			}
			if claimNoise == nil {
				claimNoise = make(map[string][]string, len(marks.callKindNoise))
			}
			claimNoise[fullKey] = nil
		}
	}
	var unclearLearned map[string][]string
	if isUnclear && canPersistNoise {
		if pickedCand, okCand := candByMock[picked]; okCand {
			unclearLearned = h.learnedNoiseForDynamicUnclearPick(ctx, picked, input, live, pool, chosen, own, mockDb, n, baseOpts, pickedCand)
			if len(unclearLearned) > 0 {
				claimNoise = mergeReqBodyNoise(claimNoise, unclearLearned)
			}
		}
	}
	var emitDynamicLearnNotice func(*zap.Logger)
	if len(claimNoise) > 0 {
		claimNoise, emitDynamicLearnNotice = h.guardDynamicClaimNoise(ctx, input, live, picked, pool, mockDb, n, baseOpts, claimNoise)
	} else if isUnclear && !picked.TestModeInfo.Concurrent && len(input.body) > 0 &&
		n.noiseEngine != nil && n.noiseEngine.DetectionEnabled() && !n.noiseEngine.StrictEnabled() &&
		len(excAbsentForNoise) == 0 && !baseOpts.IndexIncomplete && !pickedBodyOversizedOrSkipped &&
		!integrations.LearnEnded(mockDb) && !integrations.InBackground(mockDb, picked.Name) &&
		!hasHeaderFallbackDiff(input, live, picked, n) {
		sameDestFits := 0
		for _, fm := range fits {
			if fm != nil && sameDestination(live, recordedDestination(fm)) {
				sameDestFits++
			}
		}
		soleSameDest := sameDestination(live, recordedDestination(picked)) &&
			(sameDestFits == 1 || (sameDestFits == 0 && outsidePausePicked))
		learnScope := resolveHTTPLearnScope(ctx, mockDb)
		allowUnclearWordLearn := soleSameDest && canPersistNoise && learnScope != mocknoise.ScopePresentPause
		if !allowUnclearWordLearn && soleSameDest &&
			learnScope == mocknoise.ScopePresentPause {
			if curPause, sched, hasPause := integrations.CurrentPauseIndex(mockDb); hasPause && sched != nil && !sched.Contains(recordedTimestampOf(picked)) {
				if recPause, placed := integrations.RecordingPauseIndex(sched, picked); placed && recPause == curPause {
					allowUnclearWordLearn = true
				}
			}
		}
		if allowUnclearWordLearn {
			claimNoise, emitDynamicLearnNotice = h.evaluateDynamicClaimLearnGuard(ctx, input, live, picked, pool, mockDb, n, baseOpts)
		}
	}
	var claimed bool
	wasUsedBeforeClaim := outsidePausePicked && integrations.IsRecordingUsed(mockDb, picked)
	if tr := h.oneLoginCITrackerFor(mockDb); tr != nil && tr.consumeKeptForOwnLogin(picked.Name) {
		served, claimed, err = h.claim(claimCtx, picked, mockDb, claimNoise, nil)
		if err == nil && !claimed {
			served, err = withResponse(picked)
			claimed = err == nil && served != nil
		}
	} else {
		served, claimed, err = h.claim(claimCtx, picked, mockDb, claimNoise, nil)
	}
	if err != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, err
	}
	if !claimed {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		if wasUsedBeforeClaim {
			if outcome != nil {
				outcome.outsidePauseRefused = true
			}
			return nil, nil, false, nil
		}
		return nil, nil, true, nil
	}
	if len(claimNoise) > 0 {
		if _, dry := mockDb.(answeredOnly); !dry {
			if emitDynamicLearnNotice != nil {
				emitDynamicLearnNotice(h.Logger)
			} else {
				h.emitNoiseDetectNoticeOnce(mockDb, input, served, claimNoise)
			}
		}
	}
	if n.absent != nil {
		if absentOK := n.absent.AbsentOK(picked); absentOK != nil {
			if keys := excusedAbsentHeadersForStrict(picked, input.header, n.header, n.headerPats, absentOK); len(keys) > 0 {
				n.absent.RecordServedAbsentExcused(picked, keys)
			}
		}
	}
	if n.absentNames != nil {
		if exc := excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx)); len(exc) > 0 {
			n.absentNames.RecordExcusedAbsentHeaderNames(picked, exc)
		}
	}
	if commit != nil {
		commit()
	}
	cand := candByMock[picked]
	baseOpts.ClockZonePin.CommitFrom(cand.clockZonePin)
	commitOutsideClockPinForServed(mockDb, outsidePins, picked)
	isExactMarkedNoiseFit := cand.hasMarkedNoiseExcuse && strictFitsMock(ctx, input, live, picked, n)
	if servedTracker != nil {
		if isExactMarkedNoiseFit {
			servedTracker.recordServedWithDateSig(picked.Name, liveDateSig)
			if mockMatchesExactPathAndQuery(input, picked) {
				servedTracker.recordServedOwnExact(picked.Name)
			}
		} else {
			servedTracker.recordServedByLookalikeWithDateSig(picked.Name, liveDateSig)
		}
		servedTracker.recordWordClaim(ctx, mockDb, input, picked)
	}
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}
	if tr := h.oneLoginCITrackerFor(mockDb); tr != nil && !mockHasDifferingLoginHeader(input, picked, n) {
		host := live.host
		if host == "" {
			host = liveHost(input)
		}
		tr.recordServedOwnLogin(host, picked, func(lk string) bool {
			return n.header[lk] || len(n.headerPats[lk]) > 0
		})
	}
	if claimedELB != nil {
		notConfig := picked.Spec.Metadata["type"] != "config"
		ownExactConsumed := integrations.ExactServing(mockDb) && own != nil && own(picked) &&
			picked.TestModeInfo.Lifetime == models.LifetimePerTest && notConfig
		consumed := ownExactConsumed ||
			(picked.TestModeInfo.Lifetime == models.LifetimePerTest && picked.TestModeInfo.Consume != models.ConsumeReuse && notConfig &&
				(integrations.ExactServing(mockDb) || provenswitch.On() || !isRead)) ||
			(statefulMocks && picked.TestModeInfo.Consume == models.ConsumeCursorSaturate)
		if consumed {
			claimedELB.noteClaimed(cursorStamp, picked)
		}
	}
	if !isBucketRepeatableRead(ctx) && dynIx != nil && !integrations.ExactServing(mockDb) && hasGenBefore {
		if genAfter, hasGenAfter := integrations.StagingGenerationOf(mockDb, models.HTTP); hasGenAfter && genAfter != genBefore {
			h.dynPoolIx.noteConsumed(mockDb, dynIx, picked, len(pool))
		}
	}

	skipBareWriteClockBind := !isRead && isHTTPDataFreeWrite(input, picked) &&
		(httpIsLockRenewalWrite(input, picked) || cand.allTimeDiffs)
	skipEphemeralReadBind := isRead && allDiffsAreNonEntityEphemeral(strictDiff(ctx, input, live, picked, n))
	if bindingStore != nil && len(cand.pairs) > 0 && !isBucketRepeatableRead(ctx) && !skipBareWriteClockBind && !skipEphemeralReadBind {
		bindingStore.record(testStamp, cand.pairs)
	}
	echoed := 0
	if len(cand.pairs) > 0 {
		served, echoed = applyDynamicEchoes(h.Logger, served, cand.pairs)
	}
	if served != nil {
		if !isExactMarkedNoiseFit {
			lk, hasLK := liveCallRepeatKey(input, live)
			bindingStore.recordLookalikeAnswer(testStamp, picked.Name, lk, hasLK, picked, served, cand.pairs)
		}
		if isRead {
			bindingStore.recordLiveServedRead(testStamp, input, live, picked, served, cand.pairs, false, now)
		}
	}
	if (isUnclear || cand.loginTokenRenewal) && served != nil {
		kindOverride := ""
		reasonOverride := ""
		if cand.loginTokenRenewal {
			kindOverride = integrations.UncertainKindChangedValue
			reasonOverride = "renewed login token"
		}
		recordHTTPUncertainAnswer(mockDb, served.Name, cand, kindOverride, reasonOverride)
	}
	recordHTTPMarkedBodyFieldDiffs(mockDb, input, served, n)

	if h.Logger != nil && pairsTracker != nil {
		route := noticeRouteKey(input, served)
		if isUnclear {
			if len(unclearLearned) == 0 && len(appMadeLearned) == 0 && pairsTracker.EmitNoticeOnce("dynamicval_unclear:"+route) {
				h.Logger.Info("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)",
					zap.String("route", route),
					zap.String("mock", served.Name),
					zap.String("field", cand.unclearField),
					zap.String("reason", cand.unclearReason),
					zap.Strings("fields", cand.fields))
			}
		} else if cand.workloadClaimDiffs > 0 {
			if pairsTracker.EmitNoticeOnce("dynamicval_workload_token:" + route) {
				h.Logger.Info("HTTP replay notice: served recording for another workload service-account token (reported once per set; values omitted)",
					zap.String("route", route),
					zap.String("mock", served.Name),
					zap.Strings("fields", cand.fields))
			}
		} else if pairsTracker.EmitNoticeOnce("dynamicval_app_minted:" + route) {
			h.Logger.Info("HTTP replay notice: served recording matching app-minted dynamic request values (reported once per set; values omitted)",
				zap.String("route", route),
				zap.String("mock", served.Name),
				zap.Strings("fields", cand.fields),
				zap.Int("echoedValues", echoed))
		}
		if emitHeaderNotice == nil {
			if cls, recLbl, liveLbl := classifyLoginForMock(input, served, n); cls == loginOtherKnown {
				emitCrossLoginNoticeOnce(h.Logger, pairsTracker, input, served, recLbl, liveLbl)
			}
		}
	}
	return served, nil, false, nil
}

// strictDynamicRepeatRead answers a repeated READ (GET/HEAD) in default strict
// mode whose request carries app-made dynamic values (e.g. GET /v1/jobs/<uuid>)
// by returning a response-echoed copy of the open test's own last matching
// consumed recording (never writes, never message deliveries, never another
// test's recordings, never when the call's view moved).
func (h *HTTP) strictDynamicRepeatRead(
	ctx context.Context,
	input *req,
	mockDb integrations.MockMemDb,
	n strictNoise,
) *models.Mock {
	if input == nil || mockDb == nil || ctx.Err() != nil || integrations.MockReplaySession(mockDb) {
		return nil
	}
	consumed, oneView := integrations.ConsumedInCallView(mockDb)
	if !oneView {
		return nil
	}
	answered := FilterHTTPMocks(consumed)
	if len(answered) == 0 {
		return nil
	}
	live := liveDestination(ctx, input)
	livePairs := integrations.HeaderPreferencePairsFor(mockDb)
	hasEnvRewrites := envrewrite.Active(ctx)
	baseOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	servedTracker := servedInReplayFor(mockDb)
	bindings := bindingStore.snapshot(testStamp)
	marks := h.buildMarkedFieldChecker(mockDb, input, answered, n)
	var repeatLearnedMarkCtx *httpLearnedMarkContext
	getRepeatLearnedMarkCtx := func() *httpLearnedMarkContext {
		if repeatLearnedMarkCtx == nil {
			repeatLearnedMarkCtx = h.newHTTPLearnedMarkContext(ctx, input, live, mockDb, answered, func(field string) bool {
				return httpUserNoiseCoversFieldForStrict(field, "", "", n)
			})
		}
		return repeatLearnedMarkCtx
	}
	ctx = withHTTPMayServeStateFromStrictNoise(ctx, mockDb, input, n)
	ctx = withHTTPRule5Getter(ctx, func() *integrations.LearnedMarkRule5Lookup {
		return getRepeatLearnedMarkCtx().rule5
	})
	liveDateSig := liveReadDateSignature(input)

	var livePath, liveRawQuery string
	var liveQuery url.Values
	if input.url != nil {
		livePath = input.url.Path
		liveRawQuery = input.url.RawQuery
		liveQuery = input.url.Query()
	}

	var appCands, unclearCands []dynamicMatchCandidate
	for _, m := range answered {
		if ctx.Err() != nil {
			return nil
		}
		if m == nil || m.Spec.HTTPReq == nil || !hasHTTPResponseOrSpilled(m) ||
			hasVariables(m) || models.IsMessageDelivery(m) ||
			(integrations.S12Background(mockDb) && integrations.InBackground(mockDb, m.Name)) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if livePairs != nil && isLoginHeaderTakenByOther(input, live, m, livePairs, n) {
			continue
		}
		if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
			continue
		}
		if !httpFinalMayServe(ctx, mockDb, input, m, answered) {
			continue
		}
		candMarks := marks
		diffMock := m
		if len(m.Spec.ReqBodyNoise) > 0 || len(marks.callKindNoise) > 0 {
			lctx := getRepeatLearnedMarkCtx()
			if len(m.Spec.ReqBodyNoise) > 0 {
				effMockNoise := h.filterLearnedNoiseMapForCandidate(m, m.Spec.ReqBodyNoise, n, lctx)
				diffMock = mockWithEffectiveReqBodyNoise(m, effMockNoise)
			}
			if len(marks.callKindNoise) > 0 {
				candMarks.callKindNoise = h.filterLearnedNoiseMapForCandidate(m, marks.callKindNoise, n, lctx)
			}
		}
		diffs := strictDiff(ctx, input, live, diffMock, n)
		if len(diffs) == 0 {
			continue
		}
		// If a recording matched every non-clock field and was rejected solely
		// for a declared clock-rule violation, refuse the call rather than
		// letting a different recording bypass the clock check via unclear
		// matching.
		onlyClockDiffs := true
		for _, f := range diffs {
			if !f.clock {
				onlyClockDiffs = false
				break
			}
		}
		if onlyClockDiffs {
			return nil
		}
		candPin := baseOpts.ClockZonePin.Clone()
		if outsideToInsideClockMismatchWithPin(ctx, input, m, ownedBy(ctx), mockDb, n, candPin) {
			continue
		}
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		opts.ClockZonePin = candPin
		cand, ok := evalCandidateDynamicDiffsWithMarks(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings, candMarks)
		if !ok {
			continue
		}
		cand.clockZonePin = candPin
		if liveDateSig != "" {
			if servedTracker != nil {
				if prevSig, okSig := servedTracker.servedDateSigOf(m.Name); okSig && prevSig != "" && prevSig != liveDateSig {
					if !servedTracker.wasServedByLookalike(m.Name) ||
						cand.hasClockMismatch || !cand.exactTZTimeDiffs ||
						!allTimePairsNearClock(cand, opts.RecordedAt, baseOpts.Now, 31*24*time.Hour) {
						continue
					}
				}
			}
			if cand.hasClockMismatch && !cand.exactTZTimeDiffs {
				continue
			}
		}
		if cand.anyUnclear {
			if integrations.BorrowedByChangedCall(mockDb, m.Name, httpChangedVerdictForR1(diffs, cand, candMarks)) {
				continue
			}
			// An already-used recording must never answer an unproved changed
			// value (such as /accounts/U11 after /accounts/U7 or /accounts/9
			// after /accounts/7); only noise-marked fields or moved clock
			// timestamps remain eligible on a repeat read.
			markedNoise := allDiffsMarkedAsNoise(diffs, candMarks)
			clockMoved := (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasClockMismatch && !cand.hasNonDateOrTimeDiff
			if !markedNoise && !clockMoved && (!cand.allMaskedURLUnclear || provenswitch.On()) {
				continue
			}
			// A repeated read whose custom/request header changed to a
			// different non-app-made value must not match via Unclear fallback.
			if !liveReadHeadersEqual(input.header, m.Spec.HTTPReq.Header, n) {
				continue
			}
			unclearCands = append(unclearCands, cand)
		} else {
			if integrations.IsOutsideEveryTestRecording(mockDb, m) {
				markedNoise := allDiffsMarkedAsNoise(diffs, candMarks)
				clockOnly := (cand.allTimeDiffs || cand.exactTZTimeDiffs) && !cand.hasClockMismatch && !cand.hasNonDateOrTimeDiff
				if !markedNoise && !clockOnly && !allDiffsAreNonEntityEphemeralAllowedByRule5(ctx, mockDb, answered, input, m, diffs) {
					continue
				}
			}
			if !liveReadHeadersEqual(input.header, m.Spec.HTTPReq.Header, n) {
				continue
			}
			appCands = append(appCands, cand)
		}
	}

	chosen := appCands
	if len(chosen) == 0 {
		chosen = unclearCands
	}
	if len(chosen) == 0 {
		return nil
	}
	allMovedTime := len(chosen) > 0
	for _, c := range chosen {
		if !c.allTimeDiffs {
			allMovedTime = false
			break
		}
	}
	if !allMovedTime && h.hasExactCallElsewhereInSet(ctx, input, live, mockDb, n) {
		return nil
	}
	maxBound := 0
	for _, c := range chosen {
		if c.boundHits > maxBound {
			maxBound = c.boundHits
		}
	}
	if maxBound > 0 {
		var boundChosen []dynamicMatchCandidate
		for _, c := range chosen {
			if c.boundHits == maxBound {
				boundChosen = append(boundChosen, c)
			}
		}
		if len(boundChosen) > 0 {
			chosen = boundChosen
		}
	}
	chosen = preferKnownZoneClockCandidates(chosen)
	for _, requireSameHost := range []bool{true, false} {
		for i := len(chosen) - 1; i >= 0; i-- {
			c := chosen[i]
			sameHost := sameDestination(live, recordedDestination(c.mock))
			if requireSameHost != sameHost {
				continue
			}
			if !c.mock.StatesLifetime() && !sameHost {
				continue
			}
			served, respErr := withResponse(c.mock)
			if respErr != nil || served == nil {
				continue
			}
			echoed := 0
			if len(c.pairs) > 0 {
				served, echoed = applyDynamicEchoes(h.Logger, served, c.pairs)
			}
			if c.anyUnclear && served != nil {
				recordHTTPUncertainAnswer(mockDb, served.Name, c, "", "")
			}
			if h.Logger != nil && livePairs != nil {
				route := noticeRouteKey(input, served)
				if c.anyUnclear {
					if livePairs.EmitNoticeOnce("dynamicval_unclear:" + route) {
						h.Logger.Info("HTTP replay notice: served recording on unclear dynamic request value (reported once per route; values omitted)",
							zap.String("route", route),
							zap.String("mock", served.Name),
							zap.String("field", c.unclearField),
							zap.String("reason", c.unclearReason),
							zap.Strings("fields", c.fields))
					}
				} else if livePairs.EmitNoticeOnce("dynamicval_app_minted:" + route) {
					h.Logger.Info("HTTP replay notice: served recording matching app-minted dynamic request values (reported once per route; values omitted)",
						zap.String("route", route),
						zap.String("mock", served.Name),
						zap.Strings("fields", c.fields),
						zap.Int("echoedValues", echoed))
				}
			}
			baseOpts.ClockZonePin.CommitFrom(c.clockZonePin)
			return served
		}
	}
	return nil
}

// recordHTTPUncertainAnswer records a redacted uncertain-answer or date-choice
// notice on mockDb using the candidate's differing field and values, honoring
// the recording's own redacted places and mock.Noise patterns (same as
// mismatch_render.go) so no secret or redacted value ever leaks raw.
func recordHTTPUncertainAnswer(mockDb integrations.MockMemDb, mockName string, cand dynamicMatchCandidate, kindOverride, reasonOverride string) {
	field := cand.unclearField
	if field == "" && len(cand.fields) > 0 {
		field = cand.fields[0]
	}
	reason := reasonOverride
	if reason == "" {
		reason = cand.unclearReason
	}
	kind := kindOverride
	if kind == "" {
		kind = httpUncertainKind(reason)
	}
	recVal, liveVal := httpUncertainValuePair(cand, field)
	var extraRedactors []func(string) bool
	var refTimes []time.Time
	if cand.mock != nil {
		if recAt := recordedTimestampOf(cand.mock); !recAt.IsZero() {
			refTimes = append(refTimes, recAt)
		}
		if cand.mock.Spec.HTTPReq != nil {
			places := placesFor(cand.mock.Spec.HTTPReq, cand.mock.Noise)
			extraRedactors = append(extraRedactors, places.shouldRedactValue)
			if places.urlUnread || (field != "" && isRedactedPlaceField(places, field)) {
				recVal = ""
				liveVal = ""
			}
		}
	}
	integrations.RecordUncertainAnswerWithRefTimes(mockDb, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     kind,
		MockName: mockName,
		Field:    field,
		Recorded: recVal,
		Live:     liveVal,
		Reason:   reason,
	}, refTimes, extraRedactors...)
}

func isRedactedPlaceField(places redactedPlaces, field string) bool {
	if places.covers(field) {
		return true
	}
	if strings.HasPrefix(field, "header.") {
		return places.headers[strings.ToLower(strings.TrimPrefix(field, "header."))]
	}
	if field == "path" || strings.HasPrefix(field, "path.") || strings.HasPrefix(field, "path[") {
		return places.urlUnread || len(places.segments) > 0
	}
	return false
}

func httpUncertainValuePair(cand dynamicMatchCandidate, field string) (recorded, live string) {
	if field != "" {
		for i, f := range cand.fields {
			if f == field {
				if i < len(cand.recVals) {
					recorded = cand.recVals[i]
				}
				if i < len(cand.liveVals) {
					live = cand.liveVals[i]
				}
				if live == "" && recorded != "" {
					for _, pair := range cand.pairs {
						if pair.recorded == recorded {
							live = pair.live
							break
						}
					}
				}
				return recorded, live
			}
		}
	}
	if len(cand.recVals) > 0 {
		recorded = cand.recVals[0]
	}
	if len(cand.liveVals) > 0 {
		live = cand.liveVals[0]
	}
	if live == "" && recorded != "" {
		for _, pair := range cand.pairs {
			if pair.recorded == recorded {
				live = pair.live
				break
			}
		}
	}
	return recorded, live
}

func httpUncertainKind(_ string) string {
	// Only strict_clock_distance.go passes explicit UncertainKindDateChoice;
	// every other date/time or dynamic-value difference maps to changed_value.
	return integrations.UncertainKindChangedValue
}

// recordHTTPMarkedBodyFieldDiffs emits AT MOST ONE grouped notice per field
// per call (after serve) for any user-noise-marked HTTP request body text
// field (>=5 words) whose value differed between the recorded and live
// request. Short marked values (UUIDs, IDs, timestamps) stay quiet. Zero work
// when bodies match or no user body noise is configured.
func recordHTTPMarkedBodyFieldDiffs(mockDb integrations.MockMemDb, input *req, served *models.Mock, n strictNoise) {
	if mockDb == nil || input == nil || served == nil || served.Spec.HTTPReq == nil || n.body.Empty() {
		return
	}
	recBody := served.Spec.HTTPReq.Body
	if len(input.body) == 0 || len(recBody) == 0 || recBody == string(input.body) {
		return
	}
	const maxInspectBytes = 1 << 20
	if len(input.body) > maxInspectBytes || len(recBody) > maxInspectBytes {
		return
	}
	var extraRedactors []func(string) bool
	if len(served.Noise) > 0 {
		places := placesFor(served.Spec.HTTPReq, served.Noise)
		extraRedactors = append(extraRedactors, places.shouldRedactValue)
	}
	// Only an empty root key marks the entire body; a configured key named
	// "body" matches a JSON/form field literally named "body".
	wholeBodyMarked := n.body.Covers("", "", false)
	emitted := make(map[string]struct{})
	emitOnce := func(field, recVal, liveVal string) {
		if _, done := emitted[field]; done {
			return
		}
		if integrations.RecordMarkedFieldDiffNotice(mockDb, "http", served.Name, field, recVal, liveVal, 1, 1, extraRedactors...) {
			emitted[field] = struct{}{}
		}
	}

	rv, rok := input.recordedJSONDocFor(served.Spec.HTTPReq)
	lv, lok := input.decodedJSON()
	if rok && lok {
		walkMarkedJSONBodyDiffs("", rv, lv, n, wholeBodyMarked, emitOnce, 0)
		return
	}
	ct := ""
	for k, v := range served.Spec.HTTPReq.Header {
		if strings.EqualFold(k, "content-type") {
			ct = strings.ToLower(v)
			break
		}
	}
	if strings.Contains(ct, "application/x-www-form-urlencoded") {
		rf, rErr := url.ParseQuery(recBody)
		lf, lErr := url.ParseQuery(string(input.body))
		if rErr == nil && lErr == nil {
			keySet := make(map[string]struct{}, len(rf)+len(lf))
			for k := range rf {
				keySet[k] = struct{}{}
			}
			for k := range lf {
				keySet[k] = struct{}{}
			}
			keys := make([]string, 0, len(keySet))
			for k := range keySet {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				rSlice, inRec := rf[k]
				lSlice, inLive := lf[k]
				rSorted := append([]string(nil), rSlice...)
				lSorted := append([]string(nil), lSlice...)
				sort.Strings(rSorted)
				sort.Strings(lSorted)
				if slices.Equal(rSorted, lSorted) {
					continue
				}
				rVal := strings.Join(rSorted, " ")
				lVal := strings.Join(lSorted, " ")
				covered := wholeBodyMarked
				if !covered {
					switch {
					case inRec && inLive:
						covered = n.body.Covers(k, rVal, true) && n.body.Covers(k, lVal, true)
					case inRec:
						covered = n.body.Covers(k, rVal, false)
					default:
						covered = n.body.CoversAdded(k)
					}
				}
				if covered {
					emitOnce("body."+k, rVal, lVal)
				}
			}
			return
		}
	}
	if wholeBodyMarked || (n.body.Covers("", recBody, true) && n.body.Covers("", string(input.body), true)) {
		emitOnce("body", recBody, string(input.body))
	}
}

func walkMarkedJSONBodyDiffs(path string, rv, lv any, n strictNoise, parentMarked bool, emitOnce func(field, recVal, liveVal string), depth int) {
	if depth > 16 {
		return
	}
	fieldName := "body"
	if path != "" {
		fieldName = "body." + path
	}
	switch r := rv.(type) {
	case string:
		if l, ok := lv.(string); ok {
			if r == l {
				return
			}
			covered := parentMarked || (path != "" && n.body.Covers(path, r, true) && n.body.Covers(path, l, true))
			if covered {
				emitOnce(fieldName, r, l)
			}
			return
		}
		// Type change (e.g. string -> null/object) on a marked field.
		covered := parentMarked || (path != "" && n.body.Covers(path, r, false))
		if covered {
			emitOnce(fieldName, r, "")
		}
	case map[string]any:
		l, ok := lv.(map[string]any)
		if !ok {
			if ls, isStr := lv.(string); isStr && (parentMarked || (path != "" && n.body.Covers(path, ls, false))) {
				emitOnce(fieldName, "", ls)
			}
			return
		}
		if !parentMarked && path != "" && n.body.Covers(path, "", false) {
			parentMarked = true
		}
		keySet := make(map[string]struct{}, len(r)+len(l))
		for k := range r {
			keySet[k] = struct{}{}
		}
		for k := range l {
			keySet[k] = struct{}{}
		}
		keys := make([]string, 0, len(keySet))
		for k := range keySet {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			childPath := k
			if path != "" {
				childPath = path + "." + k
			}
			rChild, inR := r[k]
			lChild, inL := l[k]
			switch {
			case inR && inL:
				walkMarkedJSONBodyDiffs(childPath, rChild, lChild, n, parentMarked, emitOnce, depth+1)
			case inR:
				if rs, ok := rChild.(string); ok && (parentMarked || n.body.Covers(childPath, rs, false)) {
					emitOnce("body."+childPath, rs, "")
				}
			default:
				if ls, ok := lChild.(string); ok && (parentMarked || n.body.CoversAdded(childPath)) {
					emitOnce("body."+childPath, "", ls)
				}
			}
		}
	case []any:
		l, ok := lv.([]any)
		if !ok {
			if ls, isStr := lv.(string); isStr && (parentMarked || (path != "" && n.body.Covers(path, ls, false))) {
				emitOnce(fieldName, "", ls)
			}
			return
		}
		if !parentMarked && path != "" && n.body.Covers(path, "", false) {
			parentMarked = true
		}
		childPath := path + "[]"
		limit := len(r)
		if len(l) > limit {
			limit = len(l)
		}
		if limit > 256 {
			limit = 256
		}
		for i := 0; i < limit; i++ {
			var rc, lc any
			if i < len(r) {
				rc = r[i]
			}
			if i < len(l) {
				lc = l[i]
			}
			walkMarkedJSONBodyDiffs(childPath, rc, lc, n, parentMarked, emitOnce, depth+1)
		}
	default:
		if ls, ok := lv.(string); ok && (parentMarked || (path != "" && n.body.Covers(path, ls, false))) {
			emitOnce(fieldName, "", ls)
		}
	}
}

// filterDynamicRouteCandidates narrows cands to recordings whose HTTP method
// and dynamic route shape can fit the live request, preserving recorded order
// with zero allocations when every candidate already fits.
func filterDynamicRouteCandidates(cands []*models.Mock, method, livePath string, liveQuery url.Values, n strictNoise, hasEnvRewrites bool) []*models.Mock {
	if len(cands) == 0 {
		return nil
	}
	var out []*models.Mock
	for i, m := range cands {
		if m != nil && m.Spec.HTTPReq != nil && string(m.Spec.HTTPReq.Method) == method &&
			(hasEnvRewrites || mayFitDynamicRoute(livePath, liveQuery, m, n)) {
			if out != nil {
				out = append(out, m)
			}
			continue
		}
		if out == nil {
			out = make([]*models.Mock, i, len(cands)-1)
			copy(out, cands[:i])
		}
	}
	if out == nil {
		return cands
	}
	return out
}

// dynSegBucketKey returns a route-scoped cache key for segBucket so distinct
// routes sharing a method and segment count (e.g. POST /v1/charges vs
// POST /v1/batch) never share a cached equal-leaf bucket, while requests
// differing only in dynamic path segments (e.g. UUIDs) share one bucket.
func dynSegBucketKey(method, livePath string, liveQuery url.Values, n strictNoise) string {
	if len(n.url) > 0 {
		return "seg:" + method + "\x00url\x00" + strconv.Itoa(countPathSegments(livePath))
	}
	var sb strings.Builder
	sb.Grow(len(method) + len(livePath) + 16)
	sb.WriteString("seg:")
	sb.WriteString(method)
	sb.WriteByte('\x00')
	segs := strings.Split(livePath, "/")
	for i := 0; i < len(segs); i++ {
		if i > 0 {
			sb.WriteByte('/')
		}
		if runLen := datedFolderRunLen(segs, i); runLen > 0 {
			for j := 0; j < runLen; j++ {
				if j > 0 {
					sb.WriteByte('/')
				}
				sb.WriteByte('*')
			}
			i += runLen - 1
			continue
		}
		if runLen := partitionedDatePathRunLen(segs, i); runLen > 0 {
			for j := 0; j < runLen; j++ {
				if j > 0 {
					sb.WriteByte('/')
				}
				sb.WriteByte('*')
			}
			i += runLen - 1
			continue
		}
		s := segs[i]
		if s == "" || isStaticRouteSegment(s) {
			sb.WriteString(s)
		} else {
			sb.WriteByte('*')
		}
	}
	if len(liveQuery) > 0 {
		var keys []string
		for k := range liveQuery {
			if isKeployQueryKey(k) {
				continue
			}
			keys = append(keys, k)
		}
		if len(keys) > 0 {
			sort.Strings(keys)
			sb.WriteString("\x00?")
			for i, k := range keys {
				if i > 0 {
					sb.WriteByte('\x00')
				}
				sb.WriteString(k)
			}
		}
	}
	return sb.String()
}

// mayFitDynamicRoute rejects off-route recordings in O(1) before invoking
// strictDiff by checking path segment count, static word/integer route
// segments, and query parameter key sets.
func mayFitDynamicRoute(livePath string, liveQuery url.Values, m *models.Mock, n strictNoise) bool {
	if learnsURL(m) || len(n.url) > 0 || (len(m.Noise) > 0 && hasURLRedaction()) {
		return true
	}
	recPath, recQuery := recordedStrictURL(m)
	if recPath != livePath {
		if strings.Count(recPath, "/") != strings.Count(livePath, "/") {
			return false
		}
		maxStaticDiffs := 0
		if mockMayHaveMaskedURL(m) {
			maxStaticDiffs = 1
		}
		staticDiffs := 0
		recSegs := strings.Split(recPath, "/")
		liveSegs := strings.Split(livePath, "/")
		isWriteRoute := m != nil && m.Spec.HTTPReq != nil && isStrictHTTPWriteMethod(string(m.Spec.HTTPReq.Method))
		for i := 0; i < len(recSegs); i++ {
			if runLen, _, _, _, ok := matchDatedFolderRun(recSegs, liveSegs, i); ok {
				i += runLen - 1
				continue
			}
			if runLen, _, _, ok := matchPartitionedDatePathRun(recSegs, liveSegs, i); ok {
				i += runLen - 1
				continue
			}
			rs, ls := recSegs[i], liveSegs[i]
			if rs == ls {
				continue
			}
			if rs == "" || ls == "" {
				return false
			}
			if isWriteRoute && isAllASCIIDigits(rs) && isAllASCIIDigits(ls) {
				continue
			}
			if isStaticRouteSegment(rs) && isStaticRouteSegment(ls) {
				staticDiffs++
				if staticDiffs > maxStaticDiffs {
					return false
				}
			}
		}
	}
	if len(recQuery) == 0 && len(liveQuery) == 0 {
		return true
	}
	for k := range recQuery {
		if isKeployQueryKey(k) {
			continue
		}
		if _, ok := liveQuery[k]; !ok {
			return false
		}
	}
	for k := range liveQuery {
		if isKeployQueryKey(k) {
			continue
		}
		if _, ok := recQuery[k]; !ok {
			return false
		}
	}
	return true
}

func recordedTimestampOf(m *models.Mock) time.Time {
	if m == nil {
		return time.Time{}
	}
	if !m.Spec.ReqTimestampMock.IsZero() {
		return m.Spec.ReqTimestampMock
	}
	if m.Spec.HTTPReq != nil {
		return m.Spec.HTTPReq.Timestamp
	}
	return time.Time{}
}

func isStaticRouteSegment(s string) bool {
	if len(s) < 20 && isSingleCaseASCIIWord(s) {
		if len(s) >= 8 && isAllHexASCII(s) {
			return false
		}
		return true
	}
	return isShortPlainNumber(s) && !isCompactDateOrMinute(s)
}

func isAllHexASCII(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func isCompactDateOrMinute(s string) bool {
	if !isAllDigits(s) {
		return false
	}
	switch len(s) {
	case 4:
		v, err := strconv.Atoi(s)
		return err == nil && v >= 2000 && v <= 2100
	case 6:
		t, err := time.Parse("200601", s)
		return err == nil && t.Year() >= 2000 && t.Year() <= 2100
	case 8:
		if _, err := time.Parse("20060102", s); err == nil {
			return true
		}
		v, err := strconv.Atoi(s)
		return err == nil && v >= 25000000 && v <= 40000000
	default:
		return false
	}
}

// isSingleCaseASCIIWord reports whether s is a non-empty pure single-case
// ASCII word ([a-z]+ or [A-Z]+ with no digits, underscores, hyphens, or mixed
// case), which is a strict subset of dynamicval's own plain-word refusal.
func isSingleCaseASCIIWord(s string) bool {
	if len(s) == 0 {
		return false
	}
	allLower, allUpper := true, true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			allUpper = false
		} else if c >= 'A' && c <= 'Z' {
			allLower = false
		} else {
			return false
		}
	}
	return allLower || allUpper
}

// isLabelWord reports whether s is a non-empty ASCII label/key name
// ([a-zA-Z_-]+ with at least one letter), used ONLY when stripping matching
// affix labels (e.g. "app_events_", "_orders") or splitting "key=value" pairs.
func isLabelWord(s string) bool {
	if len(s) == 0 {
		return false
	}
	hasLetter := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasLetter = true
			continue
		}
		if c == '-' || c == '_' {
			continue
		}
		return false
	}
	return hasLetter
}

func isShortPlainNumber(s string) bool {
	if len(s) == 0 || len(s) >= 10 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// singleFitNoDynamicHeaderRankWork reports whether every non-meaning header
// (including login headers such as Authorization, Cookie, and X-Api-Key) is
// byte-equal between live and rec, so authenticated REST APIs with a steady
// token take the O(1) fast path while differing login headers still run
// rankHeaderFits.
func singleFitNoDynamicHeaderRankWork(live map[string][]string, rec map[string]string, n strictNoise) bool {
	for hk, rv := range rec {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		lvs := live[hk]
		if len(lvs) == 0 {
			for lhk, vs := range live {
				if strings.EqualFold(lhk, hk) {
					lvs = vs
					break
				}
			}
		}
		if len(lvs) != 1 || lvs[0] != rv {
			return false
		}
	}
	for hk := range live {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		if _, exact := rec[hk]; exact {
			continue
		}
		if !outsideHasHeaderKeyCI(rec, lk) {
			return false
		}
	}
	return true
}

func isPHCPasswordHash(s string) bool {
	return strings.HasPrefix(s, "$argon2") ||
		strings.HasPrefix(s, "$2a$") ||
		strings.HasPrefix(s, "$2b$") ||
		strings.HasPrefix(s, "$2y$") ||
		strings.HasPrefix(s, "$scrypt$") ||
		strings.HasPrefix(s, "$pbkdf2") ||
		(strings.HasPrefix(s, "pbkdf2_") && strings.Count(s, "$") >= 3)
}

func isJWTLike(s string) bool {
	return strings.HasPrefix(s, "eyJ") && strings.Count(s, ".") == 2
}

// isTimestampLikeString recognizes Unix epochs (integer and fractional
// seconds), ISO dates/compact timestamps, SQL space-separated timestamps, and
// HTTP/RFC3339 dates using O(1) prefix and separator guards so non-date
// strings reject without calling time.Parse.
func isTimestampLikeString(s string) bool {
	n := len(s)
	if n < 8 || n > 40 {
		return false
	}
	if isAllDigits(s) {
		// 10/13/16/19-digit Unix epochs (seconds/ms/us/ns).
		return (n == 10 || n == 13 || n == 16 || n == 19) && (s[0] == '1' || s[0] == '2')
	}
	if dot := strings.IndexByte(s, '.'); dot == 10 && (s[0] == '1' || s[0] == '2') &&
		isAllDigits(s[:dot]) && n > dot+1 && n-dot-1 <= 9 && isAllDigits(s[dot+1:]) {
		return true
	}
	if n == 10 && s[4] == '-' && s[7] == '-' {
		_, err := time.Parse("2006-01-02", s)
		return err == nil
	}
	if n == 16 && s[8] == 'T' && s[15] == 'Z' {
		_, err := time.Parse("20060102T150405Z", s)
		return err == nil
	}
	if n < 19 || !strings.ContainsRune(s, ':') || !strings.ContainsAny(s, " T") {
		return false
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04:05.999999999",
		time.RFC1123,
		time.RFC1123Z,
		time.RFC850,
		time.ANSIC,
	} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isKeployQueryKey(k string) bool {
	return strings.HasPrefix(strings.ToLower(k), "keploy")
}

func shouldEchoDynamicKind(fieldPath string, kind dynamicval.Kind) bool {
	switch kind {
	case dynamicval.KindNone,
		dynamicval.KindTimestamp,
		dynamicval.KindMeasured,
		dynamicval.KindCredentialHeader,
		dynamicval.KindJWT:
		return false
	}
	return !dynamicval.IsCredentialFieldName(fieldPath)
}

type dynOutcomeKind uint8

const (
	dynSame dynOutcomeKind = iota
	dynAppMade
	dynUnclear
	dynDifferent
)

// dynRefusalReason is the closed set of reasons HTTP's dynamic judge may
// refuse a candidate. Every other condition (parse error, size limit, budget
// exhausted outside a pair probe, unknown encoding or framing, length drift)
// resolves to dynUnclear (served in recorded order, one notice).
type dynRefusalReason uint8

const (
	refuseNone dynRefusalReason = iota
	refuseMethod
	refusePathShape
	refuseMissingOrExtraKey
	refuseItemCount
	refuseMeaningHeader
	refuseDynamicValDifferent
)

func (r dynRefusalReason) String() string {
	switch r {
	case refuseMethod:
		return "method"
	case refusePathShape:
		return "path_shape"
	case refuseMissingOrExtraKey:
		return "missing_or_extra_key"
	case refuseItemCount:
		return "item_count"
	case refuseMeaningHeader:
		return "meaning_header"
	case refuseDynamicValDifferent:
		return "dynamicval_different"
	default:
		return "none"
	}
}

type dynJudgeResult struct {
	kind   dynOutcomeKind
	reason dynRefusalReason
	place  string
}

func judgeDifferent(reason dynRefusalReason, place string) dynJudgeResult {
	if reason == refuseNone {
		panic("http dynamic judge: refusal without a closed reason")
	}
	return dynJudgeResult{kind: dynDifferent, reason: reason, place: place}
}

type dynamicEvalState struct {
	ctx                     context.Context
	mock                    *models.Mock
	allowUnclear            bool
	isWrite                 bool
	isReadLookup            bool
	inPairProbe             bool
	piiMaskSlotsLeft        int
	inNestedText            bool
	nestedJSONDepth         int
	fields                  []string
	recVals                 []string
	liveVals                []string
	timePairs               [][2]string
	pairs                   []dynamicEchoPair
	seenPair                map[string]bool
	boundHits               int
	anyLiveBound            bool
	anyUnclear              bool
	unclearCount            int
	anyEarlierAnswerUnclear bool
	unclearNonIndexIncomp   bool
	unclearMayBeAppMade     bool
	unclearNonMeasured      bool
	unclearInURL            bool
	unclearInPath           bool
	unclearInQuery          bool
	queryCursorDiff         bool
	queryCursorParam        string
	queryCursorLiveVal      string
	pathMarkedByNoise       bool
	writePathDigitsDiff     bool
	pathLongIDExempt        bool
	hasTimeDiff             bool
	hasNonTimeDiff          bool
	hasNonExactTZTimeDiff   bool
	rule5FieldOverride      string
	hasClockMismatch        bool
	hasNonDateOrTimeDiff    bool
	liveMovedDate           time.Time
	hasLiveMovedDate        bool
	listElemMovedDates      map[string]time.Time
	marks                   markedFieldChecker
	colMatch                *httpWriteColMatcher
	deliveredFakes          *mocknoise.DeliveredFakes
	recMock                 *models.Mock
	hasMarkedNoiseExcuse    bool
	maskedURLUnclearCount   int
	workloadClaimDiffs      int
	hasDatedShortNum        bool
	datedShortNumDist       uint64
	bodyReordered           bool
	hasOverlapText          bool
	unclearField            string
	unclearReason           string
	rule5Refused            bool
	refusalReason           dynRefusalReason
	refusalPlace            string
}

func (s *dynamicEvalState) learnedMarkAllowsDiff(fieldPath, recVal, liveVal string) bool {
	if !s.marks.allowsDiff(fieldPath, recVal, liveVal) {
		return false
	}
	if s.marks.allowsUserDiff(fieldPath, recVal, liveVal) {
		return true
	}
	r5Field := fieldPath
	if s.rule5FieldOverride != "" && fieldPath == "path" {
		r5Field = s.rule5FieldOverride
	}
	if httpUnclearValueIsMaskedOrRedacted(s.recMock, r5Field, recVal, liveVal) {
		return true
	}
	if r5 := httpRule5From(s.ctx); r5 != nil && s.recMock != nil &&
		r5.RefusesField(s.recMock, httpRule5FieldKey(r5Field), recVal, liveVal) {
		s.rule5Refused = true
		return false
	}
	if ctxDb, _ := s.ctx.Value(storeKey{}).(integrations.MockMemDb); !isHTTPBeforeFirstTest(ctxDb) && s.recMock != nil && isHTTPWhoEntityField(fieldPath) {
		s.rule5Refused = true
		return false
	}
	return true
}

func (s *dynamicEvalState) noteMarkedNoiseExcuse(place string) bool {
	s.hasMarkedNoiseExcuse = true
	s.unclearMayBeAppMade = true
	s.noteUnclear(place, "field marked as noise")
	s.addField(place, "marked-noise")
	return true
}

func (s *dynamicEvalState) noteMaskedURLUnclear(place string) bool {
	s.maskedURLUnclearCount++
	s.unclearMayBeAppMade = true
	prevURL, prevPath, prevQuery := s.unclearInURL, s.unclearInPath, s.unclearInQuery
	s.noteUnclear(place, "the recorded value is masked")
	s.unclearInURL, s.unclearInPath, s.unclearInQuery = prevURL, prevPath, prevQuery
	s.addField(place, "masked")
	return true
}

// refuse is the sole refusal constructor for HTTP's dynamic value judge.
func (s *dynamicEvalState) refuse(reason dynRefusalReason, place string) bool {
	res := judgeDifferent(reason, place)
	if s.refusalReason == refuseNone {
		s.refusalReason = res.reason
		s.refusalPlace = res.place
	}
	return false
}

func (s *dynamicEvalState) markUnclear(place, why string) bool {
	s.unclearMayBeAppMade = true
	s.noteUnclear(place, why)
	s.addField(place, "unclear")
	return true
}

// liveValMayMatchAnotherAsAppMade reports whether liveVal could conceivably
// be judged app-made or clock-moved against some other recording in the same
// bucket (UUID/hex token, long digit run, date/time, URL, structured/multiline
// value, or inbound pair). Short plain opaque labels return false.
func liveValMayMatchAnotherAsAppMade(liveVal string, opts dynamicval.Options) bool {
	if len(liveVal) == 0 || len(liveVal) >= 64 || opts.IsInboundPair != nil {
		return true
	}
	if isClockDateOrTimeToken(liveVal) {
		return true
	}
	hexRun := 0
	digitRun := 0
	for i := 0; i < len(liveVal); i++ {
		c := liveVal[i]
		if c == ':' || c == '/' || c == '@' || c == '<' || c == '>' || c == '[' || c == ']' || c == '{' || c == '}' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			return true
		}
		if c >= '0' && c <= '9' {
			digitRun++
			hexRun++
		} else if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			digitRun = 0
			hexRun++
		} else {
			digitRun = 0
			hexRun = 0
		}
		if hexRun >= 8 || digitRun >= 6 {
			return true
		}
	}
	return false
}

func (s *dynamicEvalState) addPair(recVal, liveVal string) {
	s.addPairWithBind(recVal, liveVal, true)
}

func (s *dynamicEvalState) addEchoOnlyPair(recVal, liveVal string) {
	s.addPairWithBind(recVal, liveVal, false)
}

func (s *dynamicEvalState) addPairWithBind(recVal, liveVal string, bind bool) {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return
	}
	if s.seenPair == nil {
		s.seenPair = make(map[string]bool, 4)
	}
	key := recVal + "\x00" + liveVal
	if !s.seenPair[key] {
		s.seenPair[key] = true
		s.pairs = append(s.pairs, dynamicEchoPair{recorded: recVal, live: liveVal, noBind: !bind})
	} else if bind {
		for i := range s.pairs {
			if s.pairs[i].recorded == recVal && s.pairs[i].live == liveVal {
				s.pairs[i].noBind = false
				break
			}
		}
	}
}

func (s *dynamicEvalState) addField(path, recVal string) {
	s.hasNonTimeDiff = true
	s.hasNonDateOrTimeDiff = true
	s.fields = append(s.fields, path)
	s.recVals = append(s.recVals, recVal)
	s.liveVals = append(s.liveVals, "")
}

func (s *dynamicEvalState) addDateOrTimeNonMovedField(path, recVal, liveVal string) {
	s.hasNonTimeDiff = true
	s.fields = append(s.fields, path)
	s.recVals = append(s.recVals, recVal)
	s.liveVals = append(s.liveVals, liveVal)
	s.timePairs = append(s.timePairs, [2]string{recVal, liveVal})
}

func (s *dynamicEvalState) addTimeField(path, recVal, liveVal string, exactTZ bool) {
	s.hasTimeDiff = true
	if !exactTZ {
		s.hasNonExactTZTimeDiff = true
	}
	s.fields = append(s.fields, path)
	s.recVals = append(s.recVals, recVal)
	s.liveVals = append(s.liveVals, liveVal)
	s.timePairs = append(s.timePairs, [2]string{recVal, liveVal})
}

func (s *dynamicEvalState) noteUnclear(field, reason string) {
	s.noteUnclearKind(field, reason, dynamicval.KindNone)
}

func (s *dynamicEvalState) noteUnclearKind(field, reason string, kind dynamicval.Kind) {
	s.noteUnclearKindMoved(field, reason, kind, false)
}

func isASCIIHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func isUUID36(s string) bool {
	return len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' &&
		isASCIIHexString(s[0:8]) && isASCIIHexString(s[9:13]) &&
		isASCIIHexString(s[14:18]) && isASCIIHexString(s[19:23]) &&
		isASCIIHexString(s[24:36])
}

func isStrictHTTPWriteMethod(method string) bool {
	return method == stdhttp.MethodPost || method == stdhttp.MethodPut ||
		method == stdhttp.MethodPatch || method == stdhttp.MethodDelete
}

func isPathUUIDOrAppMintedPair(fieldPath, recVal, liveVal string, opts dynamicval.Options) bool {
	if (opts.IsKnownValue != nil && opts.IsKnownValue(liveVal)) ||
		(opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(liveVal)) {
		return false
	}
	if isUUID36(recVal) && isUUID36(liveVal) {
		return true
	}
	if dotR, dotL := strings.LastIndexByte(recVal, '.'), strings.LastIndexByte(liveVal, '.'); dotR > 0 && dotL > 0 {
		if isUUID36(recVal[:dotR]) && isUUID36(liveVal[:dotL]) {
			return true
		}
	}
	if v, isCal := matchHTTPDatedPathSegment(recVal, liveVal, opts); isCal {
		if v == dynamicval.VerdictAppMinted {
			return true
		}
		return sameClockDistanceAcrossZonesHTTP(recVal, opts.RecordedAt, liveVal, opts.Now) ||
			isSamePeriodStartDateHTTP(recVal, liveVal, opts.RecordedAt, opts.Now)
	}
	if dv, isDated, _ := dynamicval.MatchDatedTextVerdict(recVal, liveVal, opts); isDated {
		return dv != dynamicval.VerdictDifferent
	}
	if !isClockDateOrTimePair(recVal, opts.RecordedAt, liveVal, opts.Now) &&
		isOutsidePlainNumberedID(recVal) && isOutsidePlainNumberedID(liveVal) {
		return false
	}
	if c := urlSegmentTypeClass(recVal); c != "" && c != "digits" && c == urlSegmentTypeClass(liveVal) {
		return true
	}
	if opts.IndexIncomplete {
		completeOpts := opts
		completeOpts.IndexIncomplete = false
		vComplete, _, _ := dynamicval.MatchFieldValueVerdict(fieldPath, recVal, liveVal, completeOpts)
		if vComplete == dynamicval.VerdictAppMinted {
			return true
		}
	}
	return false
}

func isQueryLongTokenOrAppMintedPair(fieldPath, recVal, liveVal string, opts dynamicval.Options) bool {
	if (opts.IsKnownValue != nil && opts.IsKnownValue(liveVal)) ||
		(opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(liveVal)) {
		return false
	}
	if dynamicval.IsDeniedDigestFieldName(fieldPath) {
		return false
	}
	if opts.IndexIncomplete {
		completeOpts := opts
		completeOpts.IndexIncomplete = false
		vComplete, _, _ := dynamicval.MatchFieldValueVerdict(fieldPath, recVal, liveVal, completeOpts)
		if vComplete == dynamicval.VerdictAppMinted {
			return true
		}
	}
	if dynamicval.IsBase64JSONOrTextPair(recVal, liveVal) {
		return false
	}
	if dynamicval.IsBase64BinaryTokenShape(recVal, liveVal) {
		fieldOpts := opts
		fieldOpts.FieldName = fieldPath
		return dynamicval.IsBase64BinaryTokenPair(recVal, liveVal, fieldOpts)
	}
	if isUUID36(recVal) && isUUID36(liveVal) {
		return true
	}
	if reSegLongHex.MatchString(recVal) && reSegLongHex.MatchString(liveVal) {
		return true
	}
	if isClockDateOrTimePair(recVal, opts.RecordedAt, liveVal, opts.Now) {
		return true
	}
	if dv, isDated, _ := dynamicval.MatchDatedTextVerdict(recVal, liveVal, opts); isDated {
		return dv != dynamicval.VerdictDifferent
	}
	if isHighEntropyOpaqueToken(recVal) && isHighEntropyOpaqueToken(liveVal) {
		return true
	}
	if cls := queryValueTypeClass(recVal); cls != "" && cls == queryValueTypeClass(liveVal) &&
		!strings.ContainsAny(recVal, "@:./\\+= \t\r\n") && !strings.ContainsAny(liveVal, "@:./\\+= \t\r\n") {
		return true
	}
	return false
}

func isHighEntropyOpaqueToken(s string) bool {
	if len(s) < 16 || strings.ContainsAny(s, "/+= \t\r\n") {
		return false
	}
	if urlSegmentTypeClass(s) != "token" {
		return false
	}
	if !strings.Contains(s, "-") {
		return true
	}
	digits := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			digits++
		}
	}
	return len(s) >= 24 && digits >= 4
}

func isCursorQueryParamName(qKey string) bool {
	switch strings.ToLower(strings.TrimSpace(qKey)) {
	case "cursor", "page_token", "pagetoken", "next_token", "nexttoken",
		"next_page_token", "page_cursor", "after", "before",
		"continuation", "continuation_token", "starting_after", "ending_before":
		return true
	}
	return false
}

func looksLikeOpaqueBase64Cursor(s string) bool {
	if len(s) < 16 || len(s) > 4096 || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if raw, err := enc.DecodeString(s); err == nil && len(raw) >= 8 {
			return true
		}
	}
	return isHighEntropyOpaqueToken(s)
}

func isOpaqueCursorQueryPair(qKey, recVal, liveVal string, opts dynamicval.Options) bool {
	if !isCursorQueryParamName(qKey) || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if (opts.IsKnownValue != nil && opts.IsKnownValue(liveVal)) ||
		(opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(liveVal)) {
		return false
	}
	return looksLikeOpaqueBase64Cursor(recVal) && looksLikeOpaqueBase64Cursor(liveVal)
}

func hasQueryParamValueInRecordedSet(ctx context.Context, mockDb integrations.MockMemDb, pool []*models.Mock, method, livePath, param, val string) bool {
	if param == "" || val == "" {
		return false
	}
	normLive := normalizeExactPath(livePath)
	for _, m := range pool {
		if httpMockHasQueryParamValue(m, method, normLive, param, val) {
			return true
		}
	}
	if mockDb == nil {
		return false
	}
	found, complete := lookupQueryParamValueInRecordedSet(ctx, mockDb, method, normLive, param, val, true)
	return found || !complete
}

const maxHTTPOutsideQueryIndexEntries = 200000

type httpSetOutsideQuerySlot struct{ scopeRev uint64 }

type httpSetOutsideQueryState struct {
	mu        sync.Mutex
	slotKey   httpSetOutsideQuerySlot
	built     bool
	builtKey  uint64
	failedKey uint64
	building  chan struct{}
	hashes    map[[16]byte]struct{}
}

func (s *httpSetOutsideQueryState) invalidateIfStale(db integrations.MockMemDb) bool {
	curKey, ok := httpKnownSetKey(db)
	stale := !ok || curKey == 0 || !integrations.KeptGeneration(curKey)
	s.mu.Lock()
	if !s.built && s.failedKey == 0 {
		s.mu.Unlock()
		return true
	}
	if stale || (s.built && curKey != s.builtKey) || (s.failedKey != 0 && curKey != s.failedKey) {
		s.built = false
		s.builtKey = 0
		s.failedKey = 0
		s.hashes = nil
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	return false
}

func (s *httpSetOutsideQueryState) armWhenRestaged(db integrations.MockMemDb) {
	target := unwrapHTTPRootMockDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(target, s.slotKey, func() {
		if !s.invalidateIfStale(target) && !inArm.Load() {
			s.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	s.invalidateIfStale(target)
}

func httpOutsideQueryHash(method, normPath, param, val string) [16]byte {
	h := fnv.New128a()
	_, _ = h.Write([]byte(method))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(normPath))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(param))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(val))
	var out [16]byte
	h.Sum(out[:0])
	return out
}

func httpMockHasQueryParamValue(m *models.Mock, method, normLive, param, val string) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || string(m.Spec.HTTPReq.Method) != method {
		return false
	}
	rp, rq := recordedStrictURL(m)
	if normalizeExactPath(rp) != normLive {
		return false
	}
	for _, rv := range rq[param] {
		if rv == val {
			return true
		}
	}
	return false
}

// hasQueryParamValueInRecordedSetOnly checks the staged recorded set (excluding
// any caller-local pool slice) for an HTTP request on method+livePath carrying
// query param=val, walking requests only (never decoding spilled response
// bodies) and treating load errors as not-known. When the store exposes a
// stable recorded-set key and Keep storage, the set's HTTP query-value hashes
// are built once per staged set via ctx-aware singleflight and invalidated via
// WhenRestaged. If a build cannot be kept (load error or entry cap exceeded),
// failedKey records the generation so later callers walk in parallel without
// serializing behind a mutex. complete reports whether the check had no load
// error or cancellation.
func hasQueryParamValueInRecordedSetOnly(ctx context.Context, mockDb integrations.MockMemDb, method, livePath, param, val string) (bool, bool) {
	if mockDb == nil || param == "" || val == "" {
		return false, true
	}
	return lookupQueryParamValueInRecordedSet(ctx, mockDb, method, normalizeExactPath(livePath), param, val, false)
}

func lookupQueryParamValueInRecordedSet(ctx context.Context, mockDb integrations.MockMemDb, method, normLive, param, val string, failClosedOnErr bool) (bool, bool) {
	if mockDb == nil || param == "" || val == "" {
		return false, true
	}
	if ctx != nil && ctx.Err() != nil {
		return failClosedOnErr, false
	}
	var st *httpSetOutsideQueryState
	slot := httpSetOutsideQuerySlot{scopeRev: httpScopedKeepRev(mockDb)}
	if v, kept := integrations.Keep(mockDb, slot, func() any {
		return &httpSetOutsideQueryState{slotKey: slot}
	}); kept {
		st, _ = v.(*httpSetOutsideQueryState)
	}
	curKey, curOK := httpKnownSetKey(mockDb)
	targetHash := httpOutsideQueryHash(method, normLive, param, val)
	if st != nil && curOK && curKey != 0 && integrations.KeptGeneration(curKey) {
		for {
			curKey, curOK = httpKnownSetKey(mockDb)
			if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
				break
			}
			st.mu.Lock()
			if st.built && st.builtKey == curKey {
				_, hit := st.hashes[targetHash]
				st.mu.Unlock()
				return hit, true
			}
			if st.failedKey == curKey {
				st.mu.Unlock()
				break
			}
			if waitCh := st.building; waitCh != nil {
				st.mu.Unlock()
				if ctx != nil {
					select {
					case <-waitCh:
					case <-ctx.Done():
						return failClosedOnErr, false
					}
				} else {
					<-waitCh
				}
				continue
			}
			ch := make(chan struct{})
			st.building = ch
			st.mu.Unlock()

			buildFound, buildCacheable := func() (bool, bool) {
				armRestage := false
				defer func() {
					st.mu.Lock()
					if st.building == ch {
						st.building = nil
					}
					st.mu.Unlock()
					close(ch)
					if armRestage {
						st.armWhenRestaged(mockDb)
					}
				}()
				hashes := make(map[[16]byte]struct{}, 64)
				cleanBuild := true
				loadErrSeen := false
				found := false
				visit := func(_ string, load func() (*models.Mock, error)) bool {
					if ctx != nil && ctx.Err() != nil {
						cleanBuild = false
						return false
					}
					m, err := load()
					if err != nil {
						cleanBuild = false
						loadErrSeen = true
						return !failClosedOnErr
					}
					if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
						return true
					}
					mMethod := string(m.Spec.HTTPReq.Method)
					rp, rq := recordedStrictURL(m)
					if len(rq) == 0 {
						return true
					}
					normRP := normalizeExactPath(rp)
					for k, vs := range rq {
						for _, rv := range vs {
							if mMethod == method && normRP == normLive && k == param && rv == val {
								found = true
							}
							if cleanBuild {
								if len(hashes) >= maxHTTPOutsideQueryIndexEntries {
									cleanBuild = false
									hashes = nil
								} else {
									hashes[httpOutsideQueryHash(mMethod, normRP, k, rv)] = struct{}{}
								}
							}
						}
					}
					return true
				}
				rangeErrSeen := false
				whole, err := integrations.RangeAllRecordedSetRequestsOnly(mockDb, visit)
				if err != nil {
					cleanBuild = false
					rangeErrSeen = true
				} else if !whole {
					w2, err2 := integrations.RangeRecordedSet(mockDb, models.HTTP, visit)
					if err2 != nil {
						cleanBuild = false
						rangeErrSeen = true
					} else if !w2 {
						cleanBuild = false
					} else {
						whole = true
					}
				}
				ctxCanceled := ctx != nil && ctx.Err() != nil
				afterKey, afterOK := httpKnownSetKey(mockDb)
				sameGen := afterOK && afterKey == curKey && integrations.KeptGeneration(curKey)
				st.mu.Lock()
				if cleanBuild && whole && !rangeErrSeen && !loadErrSeen && !ctxCanceled && sameGen {
					st.hashes = hashes
					st.builtKey = curKey
					st.failedKey = 0
					st.built = true
					armRestage = true
				} else if !cleanBuild && !ctxCanceled && sameGen {
					st.failedKey = curKey
					armRestage = true
				}
				st.mu.Unlock()
				if failClosedOnErr && (ctxCanceled || loadErrSeen || rangeErrSeen) {
					return true, false
				}
				return found, !ctxCanceled
			}()
			return buildFound, buildCacheable
		}
	}

	found := false
	loadFailed := false
	visit := func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			loadFailed = true
			return false
		}
		m, err := load()
		if err != nil {
			loadFailed = true
			return !failClosedOnErr
		}
		if httpMockHasQueryParamValue(m, method, normLive, param, val) {
			found = true
			return false
		}
		return true
	}
	whole, err := integrations.RangeAllRecordedSetRequestsOnly(mockDb, visit)
	ctxCanceled := ctx != nil && ctx.Err() != nil
	if failClosedOnErr && (err != nil || loadFailed || ctxCanceled) {
		return true, false
	}
	if err != nil {
		return found, !ctxCanceled
	}
	if found {
		return true, true
	}
	if whole {
		return false, !ctxCanceled
	}
	_, err2 := integrations.RangeRecordedSet(mockDb, models.HTTP, visit)
	ctxCanceled = ctx != nil && ctx.Err() != nil
	if failClosedOnErr && (err2 != nil || loadFailed || ctxCanceled) {
		return true, false
	}
	return found, found || !ctxCanceled
}

func (s *dynamicEvalState) noteUnclearKindMoved(field, reason string, kind dynamicval.Kind, movedClock bool) {
	s.noteUnclearKindMovedPath(field, reason, kind, movedClock, false)
}

func (s *dynamicEvalState) noteUnclearKindMovedPath(field, reason string, kind dynamicval.Kind, movedClock, pathAppMinted bool) {
	s.anyUnclear = true
	if reason != "origin index is incomplete" || !movedClock {
		s.unclearCount++
	}
	if reason == "recorded value appeared in an earlier or overlapping answer" {
		s.anyEarlierAnswerUnclear = true
	}
	if reason != "origin index is incomplete" {
		s.unclearNonIndexIncomp = true
	}
	if kind != dynamicval.KindMeasured {
		s.unclearNonMeasured = true
	}
	if kind != dynamicval.KindMeasured && !movedClock && (field == "path" || strings.HasPrefix(field, "path.") || strings.HasPrefix(field, "query.")) {
		s.unclearInURL = true
		if reason != "field marked as noise" && reason != "PII-masked path segment differs" && !pathAppMinted && (field == "path" || strings.HasPrefix(field, "path.")) {
			s.unclearInPath = true
		}
		if reason != "field marked as noise" && reason != "PII-masked query parameter differs" && reason != "opaque cursor parameter differs" && !pathAppMinted && strings.HasPrefix(field, "query.") {
			s.unclearInQuery = true
		}
	}
	if s.unclearField == "" {
		if pathAppMinted && (field == "path" || strings.HasPrefix(field, "path.")) {
			s.unclearField = "url.path"
		} else {
			s.unclearField = field
		}
		s.unclearReason = reason
	} else if reason == dynamicval.ReasonAppStartCollidingValue {
		s.unclearReason = reason
	}
}

func isMovedClockTimePairExact(fieldPath, recVal, liveVal string, opts dynamicval.Options) (moved, exactTZ bool) {
	if opts.MockReplay || recVal == "" || liveVal == "" || recVal == liveVal || opts.RecordedAt.IsZero() {
		return false, false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	// When the replay clock shifted by less than 60s in the same zone (for
	// example, CI replaying immediately after recording), still recognize
	// moved instants whose shift tracks (now - recAt) tightly in the same
	// direction, or that crossed a rounded bucket or period boundary, while
	// continuing to refuse same-clock (shift == 0) or unrelated jumps.
	shortClockShift := !clockOrZoneMoved(opts.RecordedAt, now)
	if !shortClockShift && isMovedFractionalEpochPair(recVal, opts.RecordedAt, liveVal, now) {
		return true, true
	}
	if shortClockShift {
		clockShift := now.Sub(opts.RecordedAt)
		if clockShift == 0 {
			return false, false
		}
		const shortShiftTol = 15 * time.Second
		matchShortInstant := func(rt, lt time.Time) bool {
			if isHTTPMidnight(rt) && isHTTPMidnight(lt) {
				return false
			}
			valShift := lt.Sub(rt)
			if (clockShift > 0 && valShift <= 0) || (clockShift < 0 && valShift >= 0) {
				return false
			}
			delta := valShift - clockShift
			if delta < 0 {
				delta = -delta
			}
			return delta <= shortShiftTol
		}
		if rt, ok1 := parseHTTPInstant(recVal); ok1 {
			if lt, ok2 := parseHTTPInstant(liveVal); ok2 {
				if matchShortInstant(rt, lt) {
					return true, true
				}
				if sameB, exactUTC := sameBucketStepDistanceHTTP(recVal, liveVal, opts.RecordedAt, now); sameB {
					return true, exactUTC
				}
				if isSamePeriodStartDateHTTP(recVal, liveVal, opts.RecordedAt, now) {
					return true, true
				}
			}
		}
		if rt, lt, ok := parseHTTPEpochPair(recVal, liveVal); ok {
			if matchShortInstant(rt, lt) {
				return true, true
			}
			if sameB, exactUTC := sameBucketStepDistanceHTTP(recVal, liveVal, opts.RecordedAt, now); sameB {
				return true, exactUTC
			}
			if isSamePeriodStartDateHTTP(recVal, liveVal, opts.RecordedAt, now) {
				return true, true
			}
		}
		return false, false
	}
	clockOpts := opts
	if clockOpts.FieldName == "" {
		clockOpts.FieldName = fieldPath
	}
	// For non-midnight RFC3339/ISO/SQL instants, require the offset from each
	// clock to match within 2 minutes, or a rounded bucket step (60/30/15/10/5/1m),
	// or a period start/end timestamp (00:00:00 / 23:59:59), or the shared
	// cross-zone clock-distance helper (UTC<->local naive date+time).
	const maxNearClockDateDist = 31 * 24 * time.Hour
	nearClockPair := func(rv, lv string) bool {
		return isNearClockDateOrInstant(rv, opts.RecordedAt, now, maxNearClockDateDist) &&
			isNearClockDateOrInstant(lv, opts.RecordedAt, now, maxNearClockDateDist)
	}
	if rt, ok1 := parseHTTPInstant(recVal); ok1 {
		if lt, ok2 := parseHTTPInstant(liveVal); ok2 {
			if !isHTTPMidnight(rt) || !isHTTPMidnight(lt) {
				delta := lt.Sub(now) - rt.Sub(opts.RecordedAt)
				if delta < 0 {
					delta = -delta
				}
				if delta <= 2*time.Minute {
					return true, true
				}
				if sameB, exactUTC := sameBucketStepDistanceHTTP(recVal, liveVal, opts.RecordedAt, now); sameB {
					return true, exactUTC
				}
				if isSamePeriodStartDateHTTP(recVal, liveVal, opts.RecordedAt, now) {
					return true, true
				}
				if sameClockDistanceAcrossZonesHTTP(recVal, opts.RecordedAt, liveVal, now) {
					return true, dynamicval.SameClockDateInKnownZones(recVal, liveVal, clockOpts)
				}
				if isNaiveHTTPInstant(recVal) && isNaiveHTTPInstant(liveVal) {
					pinOpts := clockOpts
					pinOpts.IndexIncomplete = false
					if dynamicval.MatchTimestamp(recVal, liveVal, pinOpts) {
						return true, true
					}
				}
				return false, false
			}
			if isSamePeriodStartDateHTTP(recVal, liveVal, opts.RecordedAt, now) {
				_, exactPeriod := isSamePeriodStartDateHTTPInZones(recVal, liveVal, opts.RecordedAt, now)
				return true, exactPeriod
			}
			if sameClockDistanceAcrossZonesHTTP(recVal, opts.RecordedAt, liveVal, now) {
				return true, dynamicval.SameClockDateInKnownZones(rt.Format("2006-01-02"), lt.Format("2006-01-02"), clockOpts)
			}
			if nearClockPair(recVal, liveVal) && dynamicval.SameClockDistance(recVal, liveVal, clockOpts) {
				return true, dynamicval.SameClockDateInKnownZones(rt.Format("2006-01-02"), lt.Format("2006-01-02"), clockOpts)
			}
			return false, false
		}
	}
	// Unix epoch seconds (10 digits) or milliseconds (13 digits): compare exact
	// clock offsets for non-midnight instants, and calendar-day distance for
	// midnight epochs (e.g. Stripe created[gte]=<midnight>).
	if rt, lt, ok := parseHTTPEpochPair(recVal, liveVal); ok {
		if !isHTTPMidnight(rt) || !isHTTPMidnight(lt) {
			delta := lt.Sub(now) - rt.Sub(opts.RecordedAt)
			if delta < 0 {
				delta = -delta
			}
			if delta <= 2*time.Minute {
				return true, true
			}
			if sameB, exactUTC := sameBucketStepDistanceHTTP(recVal, liveVal, opts.RecordedAt, now); sameB {
				return true, exactUTC
			}
			return false, false
		}
		if nearClockPair(recVal, liveVal) && dynamicval.SameClockDistance(rt.Format(time.RFC3339), lt.Format(time.RFC3339), clockOpts) {
			return true, dynamicval.SameClockDateInKnownZones(rt.Format("2006-01-02"), lt.Format("2006-01-02"), clockOpts)
		}
		return false, false
	}
	if rPre, rISO, rSuf, ok1 := parseDelimitedEmbeddedDateKey(recVal); ok1 {
		if lPre, lISO, lSuf, ok2 := parseDelimitedEmbeddedDateKey(liveVal); ok2 && rPre == lPre && rSuf == lSuf {
			if sameClockDistanceAcrossZonesHTTP(recVal, opts.RecordedAt, liveVal, now) {
				return true, dynamicval.SameClockDateInKnownZones(rISO, lISO, clockOpts)
			}
			dayOK := nearClockPair(rISO, lISO) && dynamicval.SameClockDistance(rISO, lISO, clockOpts)
			if dayOK && dynamicval.SameClockDateInKnownZones(rISO, lISO, clockOpts) {
				return true, true
			}
			periodOK, periodExact := isSamePeriodStartDateHTTPInZones(recVal, liveVal, opts.RecordedAt, now)
			if periodOK && periodExact {
				return true, true
			}
			if dayOK {
				return true, false
			}
			if periodOK {
				return true, false
			}
			return false, false
		}
	}
	if sameClockDistanceAcrossZonesHTTP(recVal, opts.RecordedAt, liveVal, now) {
		return true, dynamicval.SameClockDateInKnownZones(recVal, liveVal, clockOpts)
	}
	dayOK := nearClockPair(recVal, liveVal) && dynamicval.SameClockDistance(recVal, liveVal, clockOpts)
	if dayOK && dynamicval.SameClockDateInKnownZones(recVal, liveVal, clockOpts) {
		return true, true
	}
	periodOK, periodExact := isSamePeriodStartDateHTTPInZones(recVal, liveVal, opts.RecordedAt, now)
	if periodOK && periodExact {
		return true, true
	}
	if dayOK {
		return true, false
	}
	if periodOK {
		return true, false
	}
	return false, false
}

func sameClockDistanceStrict(fieldPath, recVal, liveVal string, opts dynamicval.Options) (same, exactTZ bool) {
	if moved, exact := isMovedClockTimePairExact(fieldPath, recVal, liveVal, opts); moved {
		return true, exact
	}
	if recVal == "" || liveVal == "" || opts.RecordedAt.IsZero() {
		return false, false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	clockShift := now.Sub(opts.RecordedAt)
	if clockShift < 0 {
		clockShift = -clockShift
	}
	if clockShift >= time.Minute {
		return false, false
	}
	if rt, ok1 := parseHTTPInstant(recVal); ok1 {
		if lt, ok2 := parseHTTPInstant(liveVal); ok2 {
			if !isHTTPMidnight(rt) || !isHTTPMidnight(lt) {
				delta := lt.Sub(now) - rt.Sub(opts.RecordedAt)
				if delta < 0 {
					delta = -delta
				}
				return delta <= 2*time.Minute, delta <= 2*time.Minute
			}
		}
	}
	if rt, lt, ok := parseHTTPEpochPair(recVal, liveVal); ok {
		if !isHTTPMidnight(rt) || !isHTTPMidnight(lt) {
			delta := lt.Sub(now) - rt.Sub(opts.RecordedAt)
			if delta < 0 {
				delta = -delta
			}
			return delta <= 2*time.Minute, delta <= 2*time.Minute
		}
	}
	return recVal == liveVal, recVal == liveVal
}

func isHTTPMidnight(t time.Time) bool {
	return t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0
}

func isNaiveHTTPInstant(s string) bool {
	if len(s) < 19 || len(s) > 32 {
		return false
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func parseHTTPInstant(s string) (time.Time, bool) {
	if len(s) < 19 || len(s) > 40 {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func parseHTTPEpochPair(recVal, liveVal string) (time.Time, time.Time, bool) {
	n := len(recVal)
	if n != len(liveVal) || (n != 10 && n != 13 && n != 16 && n != 19) || !isAllASCIIDigits(recVal) || !isAllASCIIDigits(liveVal) {
		return time.Time{}, time.Time{}, false
	}
	rv, err1 := strconv.ParseInt(recVal, 10, 64)
	lv, err2 := strconv.ParseInt(liveVal, 10, 64)
	if err1 != nil || err2 != nil {
		return time.Time{}, time.Time{}, false
	}
	switch n {
	case 10:
		if rv < 1_000_000_000 || rv > 4_102_444_800 || lv < 1_000_000_000 || lv > 4_102_444_800 {
			return time.Time{}, time.Time{}, false
		}
		return time.Unix(rv, 0).UTC(), time.Unix(lv, 0).UTC(), true
	case 13:
		if rv < 1_000_000_000_000 || rv > 4_102_444_800_000 || lv < 1_000_000_000_000 || lv > 4_102_444_800_000 {
			return time.Time{}, time.Time{}, false
		}
		return time.UnixMilli(rv).UTC(), time.UnixMilli(lv).UTC(), true
	case 16:
		if rv < 1_000_000_000_000_000 || rv > 4_102_444_800_000_000 || lv < 1_000_000_000_000_000 || lv > 4_102_444_800_000_000 {
			return time.Time{}, time.Time{}, false
		}
		return time.UnixMicro(rv).UTC(), time.UnixMicro(lv).UTC(), true
	case 19:
		if rv < 1_000_000_000_000_000_000 || rv > 4_102_444_800_000_000_000 || lv < 1_000_000_000_000_000_000 || lv > 4_102_444_800_000_000_000 {
			return time.Time{}, time.Time{}, false
		}
		return time.Unix(0, rv).UTC(), time.Unix(0, lv).UTC(), true
	}
	return time.Time{}, time.Time{}, false
}

// parseDelimitedEmbeddedDateKey recognizes a colon-delimited composite key
// carrying exactly one plain calendar date token (for example
// visits:2026-12-24, stats:20261224, visits:user-7:2026-12-24, or
// visits:2026-12-24:total), as well as SQL/glob date prefixes (2026-12-24% or
// 2026-12-24*). It returns the exact prefix, normalized YYYY-MM-DD date, and
// exact suffix so two keys match only when their prefix and suffix are
// identical and their embedded date moved at the exact clock distance.
func parseDelimitedEmbeddedDateKey(s string) (prefix, dateISO, suffix string, ok bool) {
	if len(s) == 11 && (s[10] == '%' || s[10] == '*') {
		if t, okDate := parseHTTPPlainDate(s[:10]); okDate && t.Year() >= 1970 && t.Year() <= 2100 {
			return "", t.Format("2006-01-02"), s[10:], true
		}
	}
	if len(s) < 10 || len(s) > 128 || strings.IndexByte(s, ':') <= 0 {
		return "", "", "", false
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 {
		return "", "", "", false
	}
	foundIdx := -1
	var foundISO string
	for i, p := range parts {
		t, okDate := parseHTTPPlainDate(p)
		if !okDate || t.Year() < 1970 || t.Year() > 2100 {
			continue
		}
		if foundIdx >= 0 {
			return "", "", "", false
		}
		foundIdx = i
		foundISO = t.Format("2006-01-02")
	}
	if foundIdx < 0 {
		return "", "", "", false
	}
	if foundIdx > 0 {
		prefix = strings.Join(parts[:foundIdx], ":") + ":"
	}
	if foundIdx+1 < len(parts) {
		suffix = ":" + strings.Join(parts[foundIdx+1:], ":")
	}
	if prefix == "" && suffix == "" {
		return "", "", "", false
	}
	return prefix, foundISO, suffix, true
}

// parseDelimitedEmbeddedTimestampKey recognizes a colon-delimited composite
// key carrying a full date+time instant after a non-empty prefix (for example
// "ts:2026-12-25 14:20:00", "ts:2026-12-25T14:20:00Z", or
// "svc:ts:2026-12-25 14:20:00.123456").
func parseDelimitedEmbeddedTimestampKey(s string) (prefix, ts, suffix string, ok bool) {
	if len(s) < 21 || len(s) > 128 {
		return "", "", "", false
	}
	for i := 1; i+19 <= len(s); i++ {
		if s[i-1] != ':' {
			continue
		}
		// Quick check for YYYY-MM-DD at s[i:].
		if s[i] != '1' && s[i] != '2' {
			continue
		}
		if s[i+4] != '-' || s[i+7] != '-' || (s[i+10] != ' ' && s[i+10] != 'T' && s[i+10] != 't') {
			continue
		}
		rest := s[i:]
		if _, okInst := parseHTTPInstant(rest); okInst {
			return s[:i], rest, "", true
		}
		// Allow a trailing non-timestamp suffix separated by ':' after seconds/frac/zone.
		if end := 19; end < len(rest) {
			if _, okInst := parseHTTPInstant(rest[:end]); okInst && rest[end] == ':' && end+1 < len(rest) {
				return s[:i], rest[:end], rest[end:], true
			}
		}
	}
	return "", "", "", false
}

// embeddedTimestampMatchesClock reports whether two embedded timestamps
// (e.g. from "ts:2026-12-25 14:20:00") stand at the same clock distance from
// opts.RecordedAt and opts.Now (same-day seconds apart, next-day, or
// cross-zone), refusing shifted hours/days on the same clock instant.
func embeddedTimestampMatchesClock(fieldPath, rTS, lTS string, opts dynamicval.Options) bool {
	if opts.MockReplay || opts.RecordedAt.IsZero() {
		return false
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	if rt, ok1 := parseHTTPInstant(rTS); ok1 {
		if lt, ok2 := parseHTTPInstant(lTS); ok2 {
			delta := lt.Sub(now) - rt.Sub(opts.RecordedAt)
			if delta < 0 {
				delta = -delta
			}
			if delta <= 2*time.Minute {
				return true
			}
		}
	}
	if moved, exactTZ := isMovedClockTimePairExact(fieldPath, rTS, lTS, opts); moved && exactTZ {
		return true
	}
	return sameClockDistanceAcrossZonesHTTP(rTS, opts.RecordedAt, lTS, now)
}

func parseHTTPPlainDate(s string) (time.Time, bool) {
	n := len(s)
	if n < 8 || n > 11 {
		return time.Time{}, false
	}
	switch n {
	case 8:
		if isAllASCIIDigits(s) && (s[0] == '1' || s[0] == '2') {
			t, err := time.Parse("20060102", s)
			return t, err == nil
		}
	case 10:
		if s[4] == '-' && s[7] == '-' {
			t, err := time.Parse("2006-01-02", s)
			return t, err == nil
		}
		if s[4] == '/' && s[7] == '/' {
			t, err := time.Parse("2006/01/02", s)
			return t, err == nil
		}
		if s[4] == '.' && s[7] == '.' {
			t, err := time.Parse("2006.01.02", s)
			return t, err == nil
		}
	case 11:
		if s[2] == '-' && s[6] == '-' {
			t, err := time.Parse("02-Jan-2006", s)
			return t, err == nil
		}
	}
	return time.Time{}, false
}

func isDateOrTimestampLikePair(recVal, liveVal string) bool {
	if isTimestampLikeString(recVal) && isTimestampLikeString(liveVal) {
		return true
	}
	if _, ok1 := parseHTTPPlainDate(recVal); ok1 {
		if _, ok2 := parseHTTPPlainDate(liveVal); ok2 {
			return true
		}
	}
	if _, rHasHour, ok1 := dynamicval.ParseExtraDateForm(recVal); ok1 {
		if _, lHasHour, ok2 := dynamicval.ParseExtraDateForm(liveVal); ok2 && rHasHour == lHasHour {
			return true
		}
	}
	if _, _, rSep, ok1 := parseHTTPYearMonth(recVal); ok1 {
		if _, _, lSep, ok2 := parseHTTPYearMonth(liveVal); ok2 && rSep == lSep {
			rHasWild := len(recVal) == 8 && (recVal[7] == '%' || recVal[7] == '*')
			lHasWild := len(liveVal) == 8 && (liveVal[7] == '%' || liveVal[7] == '*')
			if rHasWild == lHasWild && (!rHasWild || recVal[7] == liveVal[7]) {
				return true
			}
		}
	}
	if rPre, _, rSuf, ok1 := parseDelimitedEmbeddedDateKey(recVal); ok1 {
		if lPre, _, lSuf, ok2 := parseDelimitedEmbeddedDateKey(liveVal); ok2 && rPre == lPre && rSuf == lSuf {
			return true
		}
	}
	if rPre, _, rSuf, ok1 := parseDelimitedEmbeddedTimestampKey(recVal); ok1 {
		if lPre, _, lSuf, ok2 := parseDelimitedEmbeddedTimestampKey(liveVal); ok2 && rPre == lPre && rSuf == lSuf {
			return true
		}
	}
	return false
}

func isUnorderedCSVQueryParam(fieldPath string) bool {
	if !strings.HasPrefix(fieldPath, "query.") {
		return false
	}
	param := strings.ToLower(strings.TrimPrefix(fieldPath, "query."))
	switch param {
	case "fields", "include", "expand", "columns", "select", "attributes", "tags", "ids":
		return true
	}
	return false
}

func isRandomCodePairForMultiQuery(rec, live string) bool {
	if rec == "" || live == "" || rec == live {
		return false
	}
	if isPlainWordForListPairing(rec) && isPlainWordForListPairing(live) {
		return false
	}
	// Reject shared-prefix codes with trailing digits (e.g. user-42 -> user-43,
	// cust-8001 -> cust-8002, order-1001 -> order-1002): Row 30 must refuse
	// those even in repeated query parameters.
	stripTrailingDigits := func(s string) (prefix string, hadDigits bool) {
		end := len(s)
		for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' {
			end--
		}
		if end == len(s) {
			return "", false
		}
		p := strings.TrimRight(s[:end], "-_:")
		if p == "" {
			return "", true
		}
		return strings.ToLower(p), true
	}
	rp, rDig := stripTrailingDigits(rec)
	lp, lDig := stripTrailingDigits(live)
	if rDig && lDig && rp != "" && rp == lp {
		return false
	}
	return true
}

func isSameCommaSeparatedSet(a, b string) bool {
	if !strings.Contains(a, ",") || !strings.Contains(b, ",") {
		return false
	}
	pa := strings.Split(a, ",")
	pb := strings.Split(b, ",")
	if len(pa) != len(pb) {
		return false
	}
	for i := range pa {
		pa[i] = strings.TrimSpace(pa[i])
		pb[i] = strings.TrimSpace(pb[i])
	}
	sort.Strings(pa)
	sort.Strings(pb)
	for i := range pa {
		if pa[i] != pb[i] {
			return false
		}
	}
	return true
}

func isAllASCIIDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isKeyEqualsPlainNumberPair reports whether recVal and liveVal are both a
// single "<asciiLetters>=<shortDigits>" literal (for example "day=25" vs
// "day=26", "month=11" vs "month=12", "y=1080" vs "y=720"). Standalone
// day/month/dimension key=number pairs are NOT calendar dates or app-minted
// values and must stay refused (unlike full multi-part paths such as
// "year=2026/month=12/day=25" or 10-digit epoch timestamps).
func isKeyEqualsPlainNumberPair(recVal, liveVal string) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	parse := func(s string) (key string, ok bool) {
		eq := strings.IndexByte(s, '=')
		if eq <= 0 || eq+1 >= len(s) || eq > 16 {
			return "", false
		}
		k := s[:eq]
		v := s[eq+1:]
		if len(v) == 0 || len(v) > 5 || !isAllASCIIDigits(v) {
			return "", false
		}
		for i := 0; i < len(k); i++ {
			c := k[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '_' {
				return "", false
			}
		}
		return strings.ToLower(k), true
	}
	rk, ok1 := parse(recVal)
	lk, ok2 := parse(liveVal)
	return ok1 && ok2 && rk == lk
}

func hasCompleteDateSiblings(vals url.Values) bool {
	hasYear, hasMonth, hasDay := false, false, false
	for k := range vals {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "year", "y":
			hasYear = true
		case "month", "m":
			hasMonth = true
		case "day", "d":
			hasDay = true
		}
	}
	return hasYear && hasMonth && hasDay
}

// isStandaloneBareDayParam reports whether a query or URL-form diff is a lone
// "day=<1..2 digits>" or "month=<1..2 digits>" parameter without complete
// year/month/day siblings. A bare day=25 vs day=26 or month=11 vs month=12
// parameter by itself is not a calendar date and must not borrow bare SQL
// column calendar-unit clock forgiveness.
func isStandaloneBareDayParam(key string, recVals, liveVals []string, recMap, liveMap url.Values) bool {
	lk := strings.ToLower(strings.TrimSpace(key))
	if lk != "day" && lk != "month" {
		return false
	}
	if len(recVals) != 1 || len(liveVals) != 1 || recVals[0] == liveVals[0] {
		return false
	}
	rv, lv := recVals[0], liveVals[0]
	if len(rv) == 0 || len(rv) > 2 || len(lv) == 0 || len(lv) > 2 || !isAllASCIIDigits(rv) || !isAllASCIIDigits(lv) {
		return false
	}
	if hasCompleteDateSiblings(recMap) && hasCompleteDateSiblings(liveMap) {
		return false
	}
	return true
}

func isPictureDimensionDigits(v string) bool {
	if len(v) < 3 || len(v) > 4 || v[0] == '0' {
		return false
	}
	return isAllASCIIDigits(v)
}

// extractPartitionedDateTuple extracts a complete '&'-separated partitioned
// calendar date (year/month/day[/hour] or y/m/d[/h]) from parsed query or
// URL-encoded form parameters. Invalid hours (e.g. hour=24) reject the tuple
// rather than falling back to day-only; picture heights (h=720, h=1080) stay
// outside the date tuple.
func extractPartitionedDateTuple(vals url.Values) (string, map[string]bool, bool) {
	if len(vals) < 3 {
		return "", nil, false
	}
	tryFamily := func(yKey, mKey, dKey, hKey string, allowPictureH bool) (string, map[string]bool, bool) {
		ys, ms, ds := vals[yKey], vals[mKey], vals[dKey]
		if len(ys) != 1 || len(ms) != 1 || len(ds) != 1 {
			return "", nil, false
		}
		base := yKey + "=" + ys[0] + "&" + mKey + "=" + ms[0] + "&" + dKey + "=" + ds[0]
		if hs, hasH := vals[hKey]; hasH && len(hs) == 1 {
			withH := base + "&" + hKey + "=" + hs[0]
			if _, hasHour, ok := dynamicval.ParseExtraDateForm(withH); ok && hasHour {
				return withH, map[string]bool{yKey: true, mKey: true, dKey: true, hKey: true}, true
			}
			if !allowPictureH || !isPictureDimensionDigits(hs[0]) {
				return "", nil, false
			}
		}
		if _, _, ok := dynamicval.ParseExtraDateForm(base); ok {
			return base, map[string]bool{yKey: true, mKey: true, dKey: true}, true
		}
		return "", nil, false
	}
	if joined, keys, ok := tryFamily("year", "month", "day", "hour", false); ok {
		return joined, keys, true
	}
	return tryFamily("y", "m", "d", "h", true)
}

func sameStringBoolSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// parsePartitionedYearMonthPair parses a 2-segment Hive monthly partition
// ("year=YYYY", "month=M(M)") without a following "day=" segment.
func parsePartitionedYearMonthPair(segs []string, idx int) (y, mo int, ok bool) {
	if idx+1 >= len(segs) {
		return 0, 0, false
	}
	if !strings.HasPrefix(segs[idx], "year=") || !strings.HasPrefix(segs[idx+1], "month=") {
		return 0, 0, false
	}
	if idx+2 < len(segs) && strings.HasPrefix(segs[idx+2], "day=") {
		return 0, 0, false
	}
	y, okY := parseDateFolderUint(segs[idx][len("year="):], 4, 4, 1970, 2100)
	if !okY {
		return 0, 0, false
	}
	mo, okM := parseDateFolderUint(segs[idx+1][len("month="):], 1, 2, 1, 12)
	if !okM {
		return 0, 0, false
	}
	return y, mo, true
}

// partitionedDatePathRunLen returns the length (2, 3, or 4 segments) of a
// single-side partitioned calendar date run starting at segs[idx]
// (year=YYYY/month=M(M)/day=D(D)[/hour=H(H)], y=YYYY/m=M(M)/d=D(D)[/h=H(H)],
// or 2-segment Hive monthly year=YYYY/month=M(M)).
func partitionedDatePathRunLen(segs []string, idx int) int {
	if idx+1 >= len(segs) {
		return 0
	}
	s0 := segs[idx]
	if !strings.HasPrefix(s0, "year=") && !strings.HasPrefix(s0, "y=") {
		return 0
	}
	if idx+3 < len(segs) {
		s3 := segs[idx+3]
		if strings.HasPrefix(s3, "hour=") || strings.HasPrefix(s3, "h=") {
			joined4 := s0 + "/" + segs[idx+1] + "/" + segs[idx+2] + "/" + s3
			if _, hasHour, ok := dynamicval.ParseExtraDateForm(joined4); ok && hasHour {
				return 4
			}
			// Invalid hour= or /h= rejects the partitioned run instead of shrinking.
			return 0
		}
	}
	if idx+2 < len(segs) {
		joined3 := s0 + "/" + segs[idx+1] + "/" + segs[idx+2]
		if _, _, ok := dynamicval.ParseExtraDateForm(joined3); ok {
			return 3
		}
	}
	if _, _, ok := parsePartitionedYearMonthPair(segs, idx); ok {
		return 2
	}
	return 0
}

// matchPartitionedDatePathRun joins adjacent partitioned date path segments
// (year=/month=/day=[/hour=], y=/m=/d=[/h=], or Hive monthly year=/month=) when
// both sides form a valid partitioned date of the same length and at least one
// segment differs.
func matchPartitionedDatePathRun(recSegs, liveSegs []string, idx int) (int, string, string, bool) {
	rLen := partitionedDatePathRunLen(recSegs, idx)
	if rLen == 0 {
		return 0, "", "", false
	}
	lLen := partitionedDatePathRunLen(liveSegs, idx)
	if lLen != rLen {
		return 0, "", "", false
	}
	differs := false
	for j := 0; j < rLen; j++ {
		if recSegs[idx+j] != liveSegs[idx+j] {
			differs = true
			break
		}
	}
	if !differs {
		return 0, "", "", false
	}
	if rLen == 2 {
		ry, rmo, okR := parsePartitionedYearMonthPair(recSegs, idx)
		ly, lmo, okL := parsePartitionedYearMonthPair(liveSegs, idx)
		if !okR || !okL {
			return 0, "", "", false
		}
		return 2, fmt.Sprintf("%04d-%02d", ry, rmo), fmt.Sprintf("%04d-%02d", ly, lmo), true
	}
	return rLen, strings.Join(recSegs[idx:idx+rLen], "/"), strings.Join(liveSegs[idx:idx+rLen], "/"), true
}

// evalValuePair evaluates a single (recVal, liveVal) pair against per-test
// bindings first, then dynamicval.MatchFieldValueVerdict and MatchURL.
func (s *dynamicEvalState) evalValuePair(fieldPath, recVal, liveVal string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if recVal == liveVal {
		return true
	}
	if !opts.MockReplay && recVal != "" && liveVal != "" {
		bound, conflict := bindings.lookup(recVal, liveVal)
		if conflict && (!isBucketRepeatableRead(s.ctx) || !isHTTPBucketUnsafeFieldName(fieldPath)) {
			return s.refuse(refuseDynamicValDifferent, fieldPath)
		}
		if bindings.hasLive(liveVal) {
			s.anyLiveBound = true
		}
		if bound {
			s.boundHits++
			if !dynamicval.IsCredentialFieldName(fieldPath) && !s.marks.allowsDiff(fieldPath, recVal, liveVal) {
				s.addPair(recVal, liveVal)
			}
			s.addField(fieldPath, recVal)
			return true
		}
	}
	if s.deliveredFakes != nil && s.deliveredFakes.MatchDiff(recVal, liveVal, s.recMock) {
		s.addField(fieldPath, recVal)
		return true
	}
	if strings.HasPrefix(recVal, "http://") || strings.HasPrefix(recVal, "https://") ||
		strings.HasPrefix(liveVal, "http://") || strings.HasPrefix(liveVal, "https://") {
		return s.evalURLValue(fieldPath, recVal, liveVal, opts, bindings)
	}
	if isKeyEqualsPlainNumberPair(recVal, liveVal) {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	if isWorkloadRoleSessionNameLongDigitPair(fieldPath, recVal, liveVal, opts) {
		s.addField(fieldPath, recVal)
		return true
	}
	if !opts.MockReplay &&
		(fieldPath == "body" || strings.HasPrefix(fieldPath, "body.") || strings.HasPrefix(fieldPath, "header.")) &&
		models.BothWorkloadTokens(recVal, liveVal) {
		s.workloadClaimDiffs += countWorkloadTokenClaimDiffs(recVal, liveVal)
		s.addField(fieldPath, recVal)
		return true
	}
	if (!s.isWrite || s.isReadLookup) && isHTTPBucketWeekdayField(fieldPath) {
		if wdDate, okWD := s.weekdayMovedDateFor(fieldPath); okWD && httpBucketWeekdayMatchesTime(liveVal, wdDate, nil) {
			s.addTimeField(fieldPath, recVal, liveVal, true)
			return true
		}
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	if isHTTPHexEncodedJSON(recVal) || isHTTPHexEncodedJSON(liveVal) {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	verdict, kind, reason := dynamicval.MatchFieldValueVerdict(fieldPath, recVal, liveVal, opts)
	switch verdict {
	case dynamicval.VerdictAppMinted:
		if mocknoise.IsWHOField(fieldPath) && !s.marks.allowsDiff(fieldPath, recVal, liveVal) {
			r5Field := fieldPath
			if s.rule5FieldOverride != "" && fieldPath == "path" {
				r5Field = s.rule5FieldOverride
			}
			if httpUnclearValueRefusedByRule5(s.ctx, s.recMock, r5Field, recVal, liveVal, reason, kind) {
				s.rule5Refused = true
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
		}
		if shouldEchoDynamicKind(fieldPath, kind) && !s.marks.allowsDiff(fieldPath, recVal, liveVal) {
			s.addPair(recVal, liveVal)
		}
		if kind == dynamicval.KindTimestamp {
			if moved, exactTZ := isMovedClockTimePairExact(fieldPath, recVal, liveVal, opts); moved {
				s.addTimeField(fieldPath, recVal, liveVal, exactTZ)
			} else if same, _ := sameClockDistanceStrict(fieldPath, recVal, liveVal, opts); same {
				s.addDateOrTimeNonMovedField(fieldPath, recVal, liveVal)
			} else {
				s.hasClockMismatch = true
				s.addDateOrTimeNonMovedField(fieldPath, recVal, liveVal)
			}
		} else {
			s.addField(fieldPath, recVal)
		}
		return true
	case dynamicval.VerdictUnclear:
		// Structure rule 1: JSON vs plain text is a structure mismatch and is
		// refused; stringified JSON on BOTH sides unwraps up to depth 4 so
		// object/array structure and leaf fields are validated strictly.
		trimmedRec, trimmedLive := strings.TrimSpace(recVal), strings.TrimSpace(liveVal)
		recLooksJSON := strings.HasPrefix(trimmedRec, "{") || strings.HasPrefix(trimmedRec, "[")
		liveLooksJSON := strings.HasPrefix(trimmedLive, "{") || strings.HasPrefix(trimmedLive, "[")
		if recLooksJSON || liveLooksJSON {
			if s.nestedJSONDepth < 4 {
				rv, rok := decodeJSONDoc([]byte(trimmedRec))
				lv, lok := decodeJSONDoc([]byte(trimmedLive))
				if rok != lok {
					return s.refuse(refusePathShape, fieldPath)
				}
				if rok && lok {
					s.nestedJSONDepth++
					matchedAny := false
					jsonOpts := opts
					jsonOpts.CutPiece = false
					ok := s.evalJSONValues(fieldPath, "", false, rv, lv, nil, jsonOpts, bindings, &matchedAny)
					s.nestedJSONDepth--
					if ok && !matchedAny {
						s.addField(fieldPath, "reordered")
						return true
					}
					return ok
				}
			} else {
				if !s.allowUnclear {
					return false
				}
				return s.markUnclear(fieldPath, "nested JSON depth limit reached")
			}
		}
		if !s.allowUnclear {
			return false
		}
		if s.marks.allowsDiff(fieldPath, recVal, liveVal) {
			if !s.learnedMarkAllowsDiff(fieldPath, recVal, liveVal) {
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
			if s.nestedJSONDepth > 0 || hasOverlapTextValue(recVal) || hasOverlapTextValue(liveVal) {
				s.hasOverlapText = true
			}
			if isDateOrTimestampLikePair(recVal, liveVal) {
				if same, _ := sameClockDistanceStrict(fieldPath, recVal, liveVal, opts); !same {
					s.hasClockMismatch = true
				}
			}
			return s.noteMarkedNoiseExcuse(fieldPath)
		}
		if !s.marks.allowsDiff(fieldPath, recVal, liveVal) &&
			(len(recVal) > 4096 || len(liveVal) > 4096) &&
			!isDateOrTimestampLikePair(recVal, liveVal) &&
			!strings.ContainsAny(recVal, " \t\r\n<>\"'") &&
			!strings.ContainsAny(liveVal, " \t\r\n<>\"'") {
			return s.refuse(refuseDynamicValDifferent, fieldPath)
		}
		r5Field := fieldPath
		if s.rule5FieldOverride != "" && fieldPath == "path" {
			r5Field = s.rule5FieldOverride
		}
		skipAlreadyRefusedQuery := strings.HasPrefix(r5Field, "query.") &&
			!isQueryLongTokenOrAppMintedPair(r5Field, recVal, liveVal, opts) &&
			(!isUnorderedCSVQueryParam(r5Field) || !isSameCommaSeparatedSet(recVal, liveVal))
		if !skipAlreadyRefusedQuery && httpUnclearValueRefusedByRule5(s.ctx, s.recMock, r5Field, recVal, liveVal, reason, kind) {
			s.rule5Refused = true
			return s.refuse(refuseDynamicValDifferent, fieldPath)
		}
		if !s.marks.allowsDiff(fieldPath, recVal, liveVal) &&
			isHTTPWhoEntityField(fieldPath) &&
			!httpUnclearValueIsMaskedOrRedacted(s.recMock, r5Field, recVal, liveVal) &&
			!isDateOrTimestampLikePair(recVal, liveVal) {
			if ctxDb, _ := s.ctx.Value(storeKey{}).(integrations.MockMemDb); !isHTTPBeforeFirstTest(ctxDb) {
				s.rule5Refused = true
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
		}
		// Whole text called Unclear by dynamicval stays Unclear: walk tokens
		// ONLY to validate embedded URLs (where a Different inside an embedded
		// URL may refuse) and to harvest app-made echo pairs.
		if !s.inNestedText &&
			kind != dynamicval.KindMeasured &&
			!isDateOrTimestampLikePair(recVal, liveVal) &&
			strings.ContainsAny(recVal, " \t\r\n<>\"'") && strings.ContainsAny(liveVal, " \t\r\n<>\"'") {
			if len(recVal) > maxDynamicTextBytes || len(liveVal) > maxDynamicTextBytes {
				return s.markUnclear(fieldPath, "text value exceeds dynamic comparison size limit")
			}
			s.inNestedText = true
			ok := s.scanUnclearTextForURLsAndEchoes(fieldPath, recVal, liveVal, reason, opts, bindings)
			s.inNestedText = false
			return ok
		}
		// Trust dynamicval's VerdictUnclear directly: serve with one per-set
		// notice. Never record Unclear pairs into per-test bindings so
		// look-alike calls never conflict; only long (>=12-byte) non-secret
		// unclear tokens may echo on whole-token boundaries.
		movedTime, exactTZ := isMovedClockTimePairExact(fieldPath, recVal, liveVal, opts)
		// A calendar date or timestamp at the exact same distance from the
		// moved clock (for example day+2..day+6 or +7d expiry replayed 1 or 3
		// days later) is app-made by clock distance, not unclear, so an equal
		// literal date from another night at a different clock distance can
		// never beat it.
		if movedTime && exactTZ && isDateOrTimestampLikePair(recVal, liveVal) &&
			reason != "origin index is incomplete" &&
			reason != "recorded value appeared in an earlier or overlapping answer" {
			s.addTimeField(fieldPath, recVal, liveVal, true)
			return true
		}
		if movedTime || isDateOrTimestampLikePair(recVal, liveVal) || liveValMayMatchAnotherAsAppMade(liveVal, opts) {
			s.unclearMayBeAppMade = true
		}
		if leaf, ok := outsideLoginLeafKey(fieldPath); ok {
			if leaf == "rolearn" || leaf == "role_arn" ||
				(leaf == "role" && kind != dynamicval.KindMeasured && !strings.ContainsAny(recVal, " \t\r\n") && !strings.ContainsAny(liveVal, " \t\r\n")) {
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
		}
		if fieldPath == "path" || strings.HasPrefix(fieldPath, "path.") ||
			strings.HasPrefix(fieldPath, "query.") ||
			fieldPath == "body" || strings.HasPrefix(fieldPath, "body.") {
			if dv, isDated, _ := dynamicval.MatchDatedTextVerdict(recVal, liveVal, opts); isDated {
				if dv == dynamicval.VerdictDifferent && !opts.IndexIncomplete {
					return s.refuse(refuseDynamicValDifferent, fieldPath)
				}
				if dist, okDist := dynamicval.CalendarDateShortNumberDistance(recVal, liveVal, opts); okDist {
					s.hasDatedShortNum = true
					s.datedShortNumDist += dist
				}
			}
		}
		pathAppMinted := !movedTime && (fieldPath == "path" || strings.HasPrefix(fieldPath, "path.")) &&
			isPathUUIDOrAppMintedPair(fieldPath, recVal, liveVal, opts)
		if pathAppMinted {
			s.pathLongIDExempt = true
		}
		queryAllowed := strings.HasPrefix(fieldPath, "query.") &&
			(movedTime || isDateOrTimestampLikePair(recVal, liveVal) || kind == dynamicval.KindMeasured || isQueryLongTokenOrAppMintedPair(fieldPath, recVal, liveVal, opts) || (isUnorderedCSVQueryParam(fieldPath) && isSameCommaSeparatedSet(recVal, liveVal)))
		s.noteUnclearKindMovedPath(fieldPath, reason, kind, movedTime, pathAppMinted || queryAllowed)
		if kind != dynamicval.KindMeasured &&
			len(recVal) >= 12 &&
			!dynamicval.IsCredentialFieldName(fieldPath) &&
			!isTimestampLikeString(recVal) &&
			!isJWTLike(recVal) &&
			!isPHCPasswordHash(recVal) {
			s.addEchoOnlyPair(recVal, liveVal)
		}
		if movedTime {
			s.addTimeField(fieldPath, recVal, liveVal, exactTZ)
		} else if isDateOrTimestampLikePair(recVal, liveVal) {
			if same, _ := sameClockDistanceStrict(fieldPath, recVal, liveVal, opts); !same {
				s.hasClockMismatch = true
			}
			s.addDateOrTimeNonMovedField(fieldPath, recVal, liveVal)
		} else {
			s.addField(fieldPath, recVal)
		}
		return true
	default:
		// A delimited composite key carrying an embedded date (e.g.
		// visits:2026-12-24, stats:20261224, visits:user-7:2026-12-24, or
		// 2026-12-24%) with identical prefix and suffix is allowed strictly
		// when the date is not known from outside and stands at the exact same
		// clock distance.
		if rPre, _, rSuf, ok1 := parseDelimitedEmbeddedDateKey(recVal); ok1 {
			if lPre, lISO, lSuf, ok2 := parseDelimitedEmbeddedDateKey(liveVal); ok2 && rPre == lPre && rSuf == lSuf {
				if opts.IsKnownValue == nil || (!opts.IsKnownValue(liveVal) && !opts.IsKnownValue(lISO)) {
					if moved, exactTZ := isMovedClockTimePairExact(fieldPath, recVal, liveVal, opts); moved && exactTZ {
						s.addTimeField(fieldPath, recVal, liveVal, true)
						return true
					}
				}
			}
		}
		if rPre, rTS, rSuf, ok1 := parseDelimitedEmbeddedTimestampKey(recVal); ok1 {
			if lPre, lTS, lSuf, ok2 := parseDelimitedEmbeddedTimestampKey(liveVal); ok2 && rPre == lPre && rSuf == lSuf {
				if opts.IsKnownValue == nil || (!opts.IsKnownValue(liveVal) && !opts.IsKnownValue(lTS)) {
					if embeddedTimestampMatchesClock(fieldPath, rTS, lTS, opts) {
						s.addTimeField(fieldPath, recVal, liveVal, true)
						return true
					}
				}
			}
		}
		// Shared cross-zone clock-distance check (UTC<->local day, hour, minute,
		// and naive date+time) when the live token is not known from outside.
		if !opts.MockReplay && !liveClockTokenKnownFromOutside(liveVal, opts) &&
			sameClockDistanceAcrossZonesHTTP(recVal, opts.RecordedAt, liveVal, opts.Now) {
			s.addTimeField(fieldPath, recVal, liveVal, true)
			return true
		}
		// A live date or timestamp that moved with the clock (e.g. yesterday
		// replayed one day later equals another recording's recorded today) can
		// trip IsKnownRecordedValue even though it did not come from this test's
		// inbound request or an earlier answer. Allow it strictly when it is
		// not known from outside and stands at the exact same clock distance.
		if !opts.MockReplay && opts.IsKnownRecordedValue != nil &&
			opts.IsKnownRecordedValue(liveVal) &&
			(opts.IsKnownValue == nil || !opts.IsKnownValue(liveVal)) &&
			isDateOrTimestampLikePair(recVal, liveVal) {
			if moved, exactTZ := isMovedClockTimePairExact(fieldPath, recVal, liveVal, opts); moved && exactTZ {
				s.addTimeField(fieldPath, recVal, liveVal, true)
				return true
			}
			// Calendar dates and timestamps are never known values (only
			// inbound request values and earlier answers in IsKnownValue stay
			// refused). When a period boundary rolls over (e.g. Friday to
			// Monday week/month rollover), the live date can equal an already-
			// claimed earlier recording's date without matching the wall-clock
			// day shift; treat it as Unclear so recorded order selects the
			// next unused recording with one notice.
			if s.allowUnclear {
				s.noteUnclearKindMoved(fieldPath, "date value differed across period boundary", dynamicval.KindTimestamp, false)
				s.hasClockMismatch = true
				s.addDateOrTimeNonMovedField(fieldPath, recVal, liveVal)
				return true
			}
		}
		if !opts.MockReplay && s.allowUnclear && (fieldPath == "body" || strings.HasPrefix(fieldPath, "body.")) && authid.IsMasked(recVal) && liveVal != "" {
			s.noteUnclear(fieldPath, "masked body value differs")
			s.addField(fieldPath, recVal)
			return true
		}
		if s.marks.allowsDiff(fieldPath, recVal, liveVal) {
			if !s.learnedMarkAllowsDiff(fieldPath, recVal, liveVal) {
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
			if s.nestedJSONDepth > 0 || hasOverlapTextValue(recVal) || hasOverlapTextValue(liveVal) {
				s.hasOverlapText = true
			}
			if isDateOrTimestampLikePair(recVal, liveVal) {
				if same, _ := sameClockDistanceStrict(fieldPath, recVal, liveVal, opts); !same {
					s.hasClockMismatch = true
				}
			}
			return s.noteMarkedNoiseExcuse(fieldPath)
		}
		if s.isWrite && s.allowUnclear && s.colMatch != nil &&
			strings.HasPrefix(fieldPath, "body.") &&
			!isDateOrTimestampLikePair(recVal, liveVal) &&
			!dynamicval.IsCredentialFieldName(fieldPath) {
			if colV, colReason := s.colMatch.matchWriteColumn(fieldPath, liveVal, opts); colV == dynamicval.VerdictUnclear {
				s.noteUnclearKindMoved(fieldPath, colReason, dynamicval.KindNone, false)
				s.addField(fieldPath, recVal)
				return true
			}
		}
		// Never override dynamicval's VerdictDifferent.
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
}

func decodeWorkloadJWTPayloadMap(rawToken string) (map[string]any, bool) {
	v := strings.TrimSpace(rawToken)
	if len(v) > 7 && strings.EqualFold(v[:7], "bearer ") {
		v = strings.TrimSpace(v[7:])
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
	}
	if err != nil || len(payload) < 2 || payload[0] != '{' {
		return nil, false
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil || claims == nil {
		return nil, false
	}
	return claims, true
}

// countWorkloadTokenClaimDiffs returns the count (0..3) of differing ordering
// claims (sub, iss, aud) between two Kubernetes workload tokens so candidates
// with equal sub/iss/aud always rank ahead of differing workload tokens.
func countWorkloadTokenClaimDiffs(recRaw, liveRaw string) int {
	recClaims, ok1 := decodeWorkloadJWTPayloadMap(recRaw)
	liveClaims, ok2 := decodeWorkloadJWTPayloadMap(liveRaw)
	if !ok1 || !ok2 {
		return 1
	}
	diffs := 0
	for _, key := range []string{"sub", "iss", "aud"} {
		rv, rOK := recClaims[key]
		lv, lOK := liveClaims[key]
		if !rOK && !lOK {
			continue
		}
		if rOK != lOK {
			diffs++
			continue
		}
		rb, err1 := json.Marshal(rv)
		lb, err2 := json.Marshal(lv)
		if err1 != nil || err2 != nil || string(rb) != string(lb) {
			diffs++
		}
	}
	return diffs
}

// equalApartFromLongDigitRuns reports whether a and b differ exclusively in
// contiguous ASCII digit runs of length >= minDigits while every non-digit byte
// matches identically (e.g. aws-go-sdk-1735190001000000000 vs
// aws-go-sdk-1735190009000000000).
func equalApartFromLongDigitRuns(a, b string, minDigits int) bool {
	if a == "" || b == "" || a == b {
		return false
	}
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	i, j := 0, 0
	anyLongDiff := false
	for i < len(a) && j < len(b) {
		if isDigit(a[i]) && isDigit(b[j]) {
			ai := i
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			bj := j
			for j < len(b) && isDigit(b[j]) {
				j++
			}
			ra, lb := a[ai:i], b[bj:j]
			if ra == lb {
				continue
			}
			if len(ra) < minDigits || len(lb) < minDigits {
				return false
			}
			anyLongDiff = true
			continue
		}
		if a[i] != b[j] {
			return false
		}
		i++
		j++
	}
	return i == len(a) && j == len(b) && anyLongDiff
}

// isWorkloadRoleSessionNameLongDigitPair reports whether fieldPath is a body
// RoleSessionName field whose recorded and live values differ solely in ASCII
// digit runs of 10 or more digits (timestamp/nanosecond session suffixes) or
// structured UUIDs with identical prefix, and the live value is not known from
// the inbound request.
func isWorkloadRoleSessionNameLongDigitPair(fieldPath, recVal, liveVal string, opts dynamicval.Options) bool {
	if opts.MockReplay {
		return false
	}
	if opts.IsKnownValue != nil && opts.IsKnownValue(liveVal) {
		return false
	}
	leaf, ok := outsideLoginLeafKey(fieldPath)
	if !ok || (leaf != "rolesessionname" && leaf != "role_session_name") {
		return false
	}
	if dynamicval.IsUUID(recVal) && dynamicval.IsUUID(liveVal) {
		return true
	}
	if len(recVal) > 36 && len(recVal) == len(liveVal) {
		pre := len(recVal) - 36
		if recVal[:pre] == liveVal[:pre] && (recVal[pre-1] == '-' || recVal[pre-1] == '_' || recVal[pre-1] == ':') &&
			dynamicval.IsUUID(recVal[pre:]) && dynamicval.IsUUID(liveVal[pre:]) {
			return true
		}
	}
	return equalApartFromLongDigitRuns(recVal, liveVal, 10)
}

func isWorkloadTokenClaimsDiff(m *models.Mock, input *req, f strictField) bool {
	if f.pattern != nil || f.clock || f.why == "" || !strings.HasPrefix(f.diff.Path, "body.") {
		return false
	}
	rv := unquoteStrictDiffVal(f.diff.Expected)
	lv := unquoteStrictDiffVal(f.diff.Actual)
	if rv == "" && lv == "" && m != nil && m.Spec.HTTPReq != nil && input != nil {
		key := strings.TrimPrefix(f.diff.Path, "body.")
		if rf, err := url.ParseQuery(string(recordedBody(m.Spec.HTTPReq))); err == nil {
			if vs := rf[key]; len(vs) == 1 {
				rv = vs[0]
			}
		}
		if lf, err := url.ParseQuery(string(input.body)); err == nil {
			if vs := lf[key]; len(vs) == 1 {
				lv = vs[0]
			}
		}
	}
	return models.BothWorkloadTokens(rv, lv)
}

func evalCandidateDynamicDiffs(
	ctx context.Context,
	input *req,
	livePath, liveRawQuery string,
	liveQuery url.Values,
	m *models.Mock,
	n strictNoise,
	diffs []strictField,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) (dynamicMatchCandidate, bool) {
	cand, res := evalCandidateDynamicDiffsWithMarksResult(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings, markedFieldChecker{})
	return cand, res.kind == dynSame || res.kind == dynAppMade || res.kind == dynUnclear
}

func evalCandidateDynamicDiffsWithMarks(
	ctx context.Context,
	input *req,
	livePath, liveRawQuery string,
	liveQuery url.Values,
	m *models.Mock,
	n strictNoise,
	diffs []strictField,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
	marks markedFieldChecker,
) (dynamicMatchCandidate, bool) {
	cand, res := evalCandidateDynamicDiffsWithMarksResult(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings, marks)
	return cand, res.kind == dynSame || res.kind == dynAppMade || res.kind == dynUnclear
}

func evalCandidateDynamicDiffsWithResult(
	ctx context.Context,
	input *req,
	livePath, liveRawQuery string,
	liveQuery url.Values,
	m *models.Mock,
	n strictNoise,
	diffs []strictField,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) (dynamicMatchCandidate, dynJudgeResult) {
	return evalCandidateDynamicDiffsWithMarksResult(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings, markedFieldChecker{})
}

func evalCandidateDynamicDiffsWithMarksResult(
	ctx context.Context,
	input *req,
	livePath, liveRawQuery string,
	liveQuery url.Values,
	m *models.Mock,
	n strictNoise,
	diffs []strictField,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
	marks markedFieldChecker,
) (dynamicMatchCandidate, dynJudgeResult) {
	if hasURLRedaction() && input != nil && input.url != nil && m != nil && m.Spec.HTTPReq != nil && len(m.Noise) > 0 {
		recRaw := strings.Trim(rawURLPathOnly(m.Spec.HTTPReq.URL), "/")
		liveRaw := strings.Trim(input.url.EscapedPath(), "/")
		if strings.Count(recRaw, "/") != strings.Count(liveRaw, "/") {
			return dynamicMatchCandidate{}, judgeDifferent(refusePathShape, "url.path")
		}
	}
	piiSlots := 0
	if !opts.MockReplay && mockMayHaveMaskedURL(m) {
		piiSlots = 1
	}
	movedDate, hasMovedDate := httpMovedCalendarDateFromDiffs(diffs)
	listElemMovedDates := httpListElementMovedDatesFromDiffs(diffs)
	st := dynamicEvalState{
		ctx:                ctx,
		mock:               m,
		allowUnclear:       !opts.MockReplay,
		isWrite:            input != nil && isStrictHTTPWriteMethod(input.method),
		isReadLookup:       input != nil && isReadOnlyOrLookupHTTPInput(input),
		piiMaskSlotsLeft:   piiSlots,
		liveMovedDate:      movedDate,
		hasLiveMovedDate:   hasMovedDate,
		listElemMovedDates: listElemMovedDates,
		marks:              marks,
		colMatch:           httpWriteColMatcherFrom(ctx),
		deliveredFakes:     httpDeliveredFakesFrom(ctx),
		recMock:            m,
	}
	refusalRes := func(fallback dynRefusalReason, place string) (dynamicMatchCandidate, dynJudgeResult) {
		if st.refusalReason != refuseNone {
			return dynamicMatchCandidate{}, judgeDifferent(st.refusalReason, st.refusalPlace)
		}
		return dynamicMatchCandidate{}, judgeDifferent(fallback, place)
	}
	var queryDiffs []strictField
	var bodyDiffs []strictField
	needRawBodyEval := false

	for _, f := range diffs {
		path := f.diff.Path
		if f.pattern != nil || f.clock || f.why != "" {
			if !opts.MockReplay && isWorkloadTokenClaimsDiff(m, input, f) {
				needRawBodyEval = true
				continue
			}
			if st.marks.strictKnownActive && st.learnedMarkAllowsDiff(path, f.diff.Expected, f.diff.Actual) {
				st.noteMarkedNoiseExcuse(path)
				continue
			}
			if strings.HasPrefix(path, "header.") {
				return refusalRes(refuseMeaningHeader, path)
			}
			return refusalRes(refuseDynamicValDifferent, path)
		}
		if f.diff.Kind != models.DiffKindValueChanged {
			if st.marks.strictKnownActive && st.learnedMarkAllowsDiff(path, f.diff.Expected, f.diff.Actual) {
				st.noteMarkedNoiseExcuse(path)
				continue
			}
			if f.diff.Kind == models.DiffKindTypeChanged {
				return refusalRes(refusePathShape, path)
			}
			if (f.diff.Kind == models.DiffKindMissingInLive || f.diff.Kind == models.DiffKindMissingInMock) && strings.HasPrefix(path, "body.") {
				needRawBodyEval = true
				continue
			}
			if (strings.HasPrefix(path, "header.") || strings.HasPrefix(path, "query.")) && st.learnedMarkAllowsDiff(path, f.diff.Expected, f.diff.Actual) {
				st.noteMarkedNoiseExcuse(path)
				continue
			}
			return refusalRes(refuseMissingOrExtraKey, path)
		}
		switch {
		case path == "method":
			return refusalRes(refuseMethod, path)
		case path == "destination" || path == "host" || path == "container":
			return refusalRes(refusePathShape, path)
		case strings.HasPrefix(path, "header."):
			if strings.EqualFold(path, "header.x-amz-copy-source") {
				recCS := headerValue(m.Spec.HTTPReq.Header, "X-Amz-Copy-Source")
				liveCS := input.header.Get("X-Amz-Copy-Source")
				if !st.evalCopySourceHeader(ctx, recCS, liveCS, opts, bindings) {
					return refusalRes(refuseDynamicValDifferent, path)
				}
				continue
			}
			if st.learnedMarkAllowsDiff(path, f.diff.Expected, f.diff.Actual) {
				if !strings.EqualFold(path, "header.authorization") || sigV4PartsHold(recordedParts(m), liveParts(ctx, input)) {
					st.noteMarkedNoiseExcuse(path)
					continue
				}
			}
			if st.deliveredFakes != nil && st.deliveredFakes.MatchDiff(f.diff.Expected, f.diff.Actual, m) {
				st.addField(path, f.diff.Expected)
				continue
			}
			// The remaining request-meaning headers and guarded headers stay equal-only.
			return refusalRes(refuseMeaningHeader, path)
		case path == "path":
			recPath, _ := recordedStrictURL(m)
			k := newStrictKnown(m, n, nil)
			k.envCtx = ctx
			st.pathMarkedByNoise = !pathHasEmptySegmentMismatch(recPath, livePath) && st.learnedMarkAllowsDiff("path", recPath, livePath)
			if !st.evalPathSegmentsWithKnown(ctx, recPath, livePath, &k, opts, bindings) {
				if st.pathMarkedByNoise && !st.rule5Refused {
					st.noteMarkedNoiseExcuse("path")
					continue
				}
				return refusalRes(refusePathShape, path)
			}
		case strings.HasPrefix(path, "query."):
			queryDiffs = append(queryDiffs, f)
		case path == "body":
			needRawBodyEval = true
		case strings.HasPrefix(path, "body."):
			if f.arrayCount ||
				(f.diff.Expected == "" && f.diff.Actual == "") ||
				strings.Contains(path, "[") ||
				isMultipartMediaType(mediaTypeKey(headerValue(m.Spec.HTTPReq.Header, "Content-Type"))) {
				needRawBodyEval = true
			} else {
				bodyDiffs = append(bodyDiffs, f)
			}
		default:
			return refusalRes(refusePathShape, path)
		}
	}

	if len(queryDiffs) > 0 {
		if !st.evalQueryDiffs(m, liveRawQuery, liveQuery, queryDiffs, n.url, opts, bindings) {
			return refusalRes(refuseDynamicValDifferent, queryDiffs[0].diff.Path)
		}
	}

	// Validate already-decoded bodyDiffs BEFORE any raw-body fallback so a
	// decoded business-value refusal on a > 1 MiB JSON body is never dropped.
	if len(bodyDiffs) > 0 {
		target := &st
		var scratch dynamicEvalState
		if needRawBodyEval {
			scratch = dynamicEvalState{ctx: st.ctx, mock: st.mock, allowUnclear: st.allowUnclear, isWrite: st.isWrite, isReadLookup: st.isReadLookup, liveMovedDate: st.liveMovedDate, hasLiveMovedDate: st.hasLiveMovedDate, listElemMovedDates: st.listElemMovedDates, marks: st.marks, colMatch: st.colMatch, deliveredFakes: st.deliveredFakes, recMock: st.recMock}
			target = &scratch
		}
		var jsonRPCChecked, jsonRPCBoth bool
		for _, f := range bodyDiffs {
			if f.arrayCount {
				return dynamicMatchCandidate{}, judgeDifferent(refuseItemCount, f.diff.Path)
			}
			fieldOpts := opts
			if f.diff.Path == "body.id" {
				if !jsonRPCChecked {
					jsonRPCChecked = true
					jsonRPCBoth = bodiesAreJSONRPCObjects(m.Spec.HTTPReq, input)
				}
				fieldOpts.JSONRPCRootID = jsonRPCBoth
			}
			if !target.evalValuePair(f.diff.Path, f.diff.Expected, f.diff.Actual, fieldOpts, bindings) {
				if target.refusalReason != refuseNone {
					return dynamicMatchCandidate{}, judgeDifferent(target.refusalReason, target.refusalPlace)
				}
				return dynamicMatchCandidate{}, judgeDifferent(refuseDynamicValDifferent, f.diff.Path)
			}
		}
	}

	if needRawBodyEval {
		rawN := n
		rawMock := m
		if (n.unmaskMarks || st.marks.strictKnownActive) && !n.noiseStrict {
			rawN = unmaskedStrictNoise(n)
			mc := *m
			mc.Spec.ReqBodyNoise = nil
			mc.Noise = nil
			rawMock = &mc
		}
		k := newStrictKnown(rawMock, rawN, nil)
		k.envCtx = ctx
		if !st.evalRawBody(m.Spec.HTTPReq, input, &k, opts, bindings) {
			whoRefused := false
			ctxDb, _ := ctx.Value(storeKey{}).(integrations.MockMemDb)
			if !st.rule5Refused && st.marks.strictKnownActive && !st.marks.unexcusedHasBody && !isHTTPBeforeFirstTest(ctxDb) {
				if st.refusalPlace != "" && isHTTPWhoEntityField(st.refusalPlace) && !isUserConfiguredBodyNoiseField(n, st.refusalPlace) {
					whoRefused = true
				}
				for _, f := range diffs {
					if whoRefused {
						break
					}
					if f.diff.Path == "" || f.clock {
						continue
					}
					if isHTTPWhoEntityField(f.diff.Path) && !isUserConfiguredBodyNoiseField(n, f.diff.Path) {
						whoRefused = true
						break
					}
				}
			}
			if !whoRefused && !st.rule5Refused && st.marks.strictKnownActive && !st.marks.unexcusedHasBody {
				added := false
				for _, f := range diffs {
					if f.diff.Path == "body" || strings.HasPrefix(f.diff.Path, "body.") {
						st.noteMarkedNoiseExcuse(f.diff.Path)
						added = true
					}
				}
				if !added {
					st.noteMarkedNoiseExcuse("body")
				}
			} else {
				return refusalRes(refuseDynamicValDifferent, "body")
			}
		}
	}

	if len(st.fields) == 0 {
		return dynamicMatchCandidate{mock: m}, dynJudgeResult{kind: dynSame}
	}
	kind := dynAppMade
	if st.anyUnclear {
		kind = dynUnclear
	}
	return dynamicMatchCandidate{
		mock:                    m,
		fields:                  st.fields,
		recVals:                 st.recVals,
		liveVals:                st.liveVals,
		timePairs:               st.timePairs,
		pairs:                   st.pairs,
		boundHits:               st.boundHits,
		anyLiveBound:            st.anyLiveBound,
		anyUnclear:              st.anyUnclear,
		unclearCount:            st.unclearCount,
		diffCount:               len(st.fields),
		anyEarlierAnswerUnclear: st.anyEarlierAnswerUnclear,
		allUnclearIndexIncomp:   st.anyUnclear && !st.unclearNonIndexIncomp,
		unclearAllPlainOpaque:   st.anyUnclear && !st.unclearMayBeAppMade,
		allUnclearMeasured:      st.anyUnclear && !st.unclearNonMeasured,
		unclearInURL:            st.unclearInURL,
		unclearInPath:           st.unclearInPath,
		unclearInQuery:          st.unclearInQuery,
		queryCursorDiff:         st.queryCursorDiff,
		queryCursorParam:        st.queryCursorParam,
		queryCursorLiveVal:      st.queryCursorLiveVal,
		writePathDigitsDiff:     st.writePathDigitsDiff,
		pathLongIDExempt:        st.pathLongIDExempt,
		allTimeDiffs:            st.hasTimeDiff && !st.hasNonTimeDiff,
		hasTimeDiff:             st.hasTimeDiff,
		exactTZTimeDiffs:        st.hasTimeDiff && !st.hasNonTimeDiff && !st.hasNonExactTZTimeDiff,
		allTimeDiffsExactTZ:     st.hasTimeDiff && !st.hasNonExactTZTimeDiff,
		hasClockMismatch:        st.hasClockMismatch,
		hasNonDateOrTimeDiff:    st.hasNonDateOrTimeDiff,
		hasMarkedNoiseExcuse:    st.hasMarkedNoiseExcuse,
		allMaskedURLUnclear:     st.maskedURLUnclearCount > 0 && st.maskedURLUnclearCount == st.unclearCount,
		workloadClaimDiffs:      st.workloadClaimDiffs,
		hasDatedShortNum:        st.hasDatedShortNum,
		datedShortNumDist:       st.datedShortNumDist,
		bodyReordered:           st.bodyReordered,
		hasOverlapText:          st.hasOverlapText,
		unclearField:            st.unclearField,
		unclearReason:           st.unclearReason,
	}, dynJudgeResult{kind: kind}
}

// evalCopySourceHeader evaluates an S3 X-Amz-Copy-Source header like a URL
// path plus optional query (e.g. ?versionId=...) using dynamicval so moves
// from tmp/<uuid>.pdf to final/<uuid>.pdf are served while static key swaps
// (/bucket/a -> /bucket/b) remain refused by dynamicval.VerdictDifferent.
func (s *dynamicEvalState) evalCopySourceHeader(ctx context.Context, recVal, liveVal string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if recVal == liveVal {
		return true
	}
	if recVal == "" || liveVal == "" {
		return s.refuse(refuseMeaningHeader, "header.x-amz-copy-source")
	}
	splitPathQuery := func(v string) (string, string) {
		if q := strings.IndexByte(v, '?'); q >= 0 {
			return v[:q], v[q+1:]
		}
		return v, ""
	}
	rPath, rRawQ := splitPathQuery(recVal)
	lPath, lRawQ := splitPathQuery(liveVal)
	if decR, err := url.PathUnescape(rPath); err == nil {
		rPath = decR
	}
	if decL, err := url.PathUnescape(lPath); err == nil {
		lPath = decL
	}
	if rPath != lPath {
		if !s.evalPathSegmentsAt(ctx, "header.x-amz-copy-source", rPath, lPath, nil, opts, bindings) {
			return false
		}
	}
	if rRawQ != lRawQ {
		rq, rerr := url.ParseQuery(rRawQ)
		lq, lerr := url.ParseQuery(lRawQ)
		if rerr != nil || lerr != nil {
			return s.markUnclear("header.x-amz-copy-source.query", "unparseable copy-source query")
		}
		if !s.evalURLQueryMap("header.x-amz-copy-source.query", rq, lq, opts, bindings) {
			return false
		}
	}
	return true
}

func hasPresignedQueryParams(q url.Values) bool {
	isAWS, isGCS, isSAS := detectPresignedFamilies(q)
	return isAWS || isGCS || isSAS
}

func isPresignedSigningKeyForFamily(lk string, isAWS, isGCS, isAzureSAS bool) bool {
	if isAWS {
		switch lk {
		case "x-amz-signature", "x-amz-credential", "x-amz-date", "x-amz-security-token",
			"x-amz-signedheaders", "x-amz-algorithm", "x-amz-expires":
			return true
		}
	}
	if isGCS {
		switch lk {
		case "x-goog-signature", "x-goog-credential", "x-goog-date",
			"x-goog-signedheaders", "x-goog-algorithm", "x-goog-expires":
			return true
		}
	}
	if isAzureSAS {
		switch lk {
		case "sig", "st", "se", "sv", "ss", "srt", "sp", "sr", "spr", "sip", "si",
			"ske", "sks", "skt", "skv", "skoid", "sktid",
			"rscc", "rscd", "rsce", "rscl", "rsct":
			return true
		}
	}
	return false
}

func detectPresignedFamilies(q url.Values) (isAWS, isGCS, isAzureSAS bool) {
	hasAmzSig, hasAmzMeta := false, false
	hasGoogSig, hasGoogMeta := false, false
	hasSasSig, hasSasMeta := false, false
	for k := range q {
		switch strings.ToLower(k) {
		case "x-amz-signature":
			hasAmzSig = true
		case "x-amz-date", "x-amz-credential":
			hasAmzMeta = true
		case "x-goog-signature":
			hasGoogSig = true
		case "x-goog-date", "x-goog-credential":
			hasGoogMeta = true
		case "sig":
			hasSasSig = true
		case "se", "st", "sv", "sp":
			hasSasMeta = true
		}
	}
	return hasAmzSig && hasAmzMeta, hasGoogSig && hasGoogMeta, hasSasSig && hasSasMeta
}

// evalPresignedQuerySubset validates only the cloud signing parameters of a
// presigned URL query via dynamicval.MatchQuery, leaving all non-signing query
// parameters and URL path segments to be judged individually so fresh filenames
// or unclear non-signing query parameters are never falsely refused.
func (s *dynamicEvalState) evalPresignedQuerySubset(fieldPath string, rq, lq url.Values, opts dynamicval.Options) (map[string]bool, bool) {
	rAWS, rGCS, rSAS := detectPresignedFamilies(rq)
	lAWS, lGCS, lSAS := detectPresignedFamilies(lq)
	isAWS := rAWS && lAWS
	isGCS := rGCS && lGCS
	isSAS := rSAS && lSAS
	if !isAWS && !isGCS && !isSAS {
		return nil, true
	}
	recSign := make(url.Values)
	liveSign := make(url.Values)
	handled := make(map[string]bool)
	for k, v := range rq {
		lk := strings.ToLower(k)
		if isPresignedSigningKeyForFamily(lk, isAWS, isGCS, isSAS) {
			recSign[k] = v
			handled[lk] = true
		}
	}
	for k, v := range lq {
		lk := strings.ToLower(k)
		if isPresignedSigningKeyForFamily(lk, isAWS, isGCS, isSAS) {
			liveSign[k] = v
			handled[lk] = true
		}
	}
	if mapsEqualURLValues(recSign, liveSign) {
		return handled, true
	}
	recRaw := recSign.Encode()
	liveRaw := liveSign.Encode()
	if kind, ok := dynamicval.MatchQuery(recRaw, liveRaw, opts); ok && kind != dynamicval.KindNone {
		s.addField(fieldPath, "presigned")
		return handled, true
	}
	if opts.IndexIncomplete {
		shapeOpts := opts
		shapeOpts.IndexIncomplete = false
		if kind, ok := dynamicval.MatchQuery(recRaw, liveRaw, shapeOpts); ok && kind != dynamicval.KindNone {
			if !s.allowUnclear {
				return nil, false
			}
			s.noteUnclear(fieldPath, "origin index incomplete for presigned query")
			s.addField(fieldPath, "presigned")
			return handled, true
		}
	}
	// When MatchQuery declines (for example an Azure SAS expiry or hour-rounded
	// X-Amz-Date at another distance from the clock), judge each changed signing
	// parameter individually: target cloud scope parts (region/service/terminator)
	// and VerdictDifferent policy parameters (e.g. X-Amz-Expires) refuse, while
	// access keys, dates, signatures, and VerdictUnclear values go through
	// dynamicval.MatchFieldValueVerdict so Unclear values are served with one notice.
	if len(recSign) != len(liveSign) {
		return nil, s.refuse(refuseMissingOrExtraKey, fieldPath)
	}
	signKeys := make([]string, 0, len(recSign))
	for k := range recSign {
		signKeys = append(signKeys, k)
	}
	sort.Strings(signKeys)
	sawUnclear := false
	unclearWhy := ""
	for _, k := range signKeys {
		rvList := recSign[k]
		lvList, exists := liveSign[k]
		if !exists {
			return nil, s.refuse(refuseMissingOrExtraKey, fieldPath+"."+k)
		}
		if len(rvList) != len(lvList) {
			return nil, s.refuse(refuseItemCount, fieldPath+"."+k)
		}
		lk := strings.ToLower(k)
		for i := range rvList {
			rv, lv := rvList[i], lvList[i]
			if rv == lv {
				continue
			}
			switch lk {
			case "x-amz-date", "x-goog-date", "st", "se", "skt", "ske":
				v, _, reason := dynamicval.MatchFieldValueVerdict(fieldPath+"."+k, rv, lv, opts)
				if v == dynamicval.VerdictDifferent {
					return nil, s.refuse(refuseDynamicValDifferent, fieldPath+"."+k)
				}
				if v == dynamicval.VerdictUnclear {
					sawUnclear = true
					if unclearWhy == "" {
						unclearWhy = reason
					}
				}
			case "x-amz-credential", "x-goog-credential":
				rParts := strings.Split(rv, "/")
				lParts := strings.Split(lv, "/")
				if len(rParts) != len(lParts) || len(rParts) < 2 {
					return nil, s.refuse(refuseDynamicValDifferent, fieldPath+"."+k)
				}
				for pi := range rParts {
					if rParts[pi] == lParts[pi] {
						continue
					}
					if pi >= 2 {
						// Parts 2+ of SigV4/GoogV4 credentials are the target
						// cloud scope (region, service such as s3/sqs, and
						// terminator), not the caller access key or date.
						return nil, s.refuse(refusePathShape, fieldPath+"."+k)
					}
					partName := fieldPath + "." + k + ".part" + strconv.Itoa(pi)
					if pi == 1 {
						partName = fieldPath + "." + k + ".date"
					}
					partOpts := opts
					partOpts.CutPiece = true
					v, _, reason := dynamicval.MatchFieldValueVerdict(partName, rParts[pi], lParts[pi], partOpts)
					if v == dynamicval.VerdictDifferent {
						return nil, s.refuse(refuseDynamicValDifferent, fieldPath+"."+k)
					}
					if v == dynamicval.VerdictUnclear {
						sawUnclear = true
						if unclearWhy == "" {
							unclearWhy = reason
						}
					}
				}
			case "x-amz-signature", "x-amz-security-token", "x-goog-signature", "sig":
				v, _, reason := dynamicval.MatchFieldValueVerdict(fieldPath+"."+k, rv, lv, opts)
				if v == dynamicval.VerdictDifferent {
					return nil, s.refuse(refuseDynamicValDifferent, fieldPath+"."+k)
				}
				if v == dynamicval.VerdictUnclear {
					sawUnclear = true
					if unclearWhy == "" {
						unclearWhy = reason
					}
				}
			default:
				// Fixed signing policy parameters (X-Amz-Expires, X-Amz-Algorithm,
				// X-Amz-SignedHeaders, Azure sv/sp/sr/etc.) are judged via
				// dynamicval: VerdictDifferent refuses (e.g. changed X-Amz-Expires
				// plain numbers), while VerdictUnclear records an unclear notice.
				v, _, reason := dynamicval.MatchFieldValueVerdict(fieldPath+"."+k, rv, lv, opts)
				if v == dynamicval.VerdictDifferent {
					return nil, s.refuse(refuseDynamicValDifferent, fieldPath+"."+k)
				}
				if v == dynamicval.VerdictUnclear {
					sawUnclear = true
					if unclearWhy == "" {
						unclearWhy = reason
					}
				}
			}
		}
	}
	if sawUnclear {
		if !s.allowUnclear {
			return nil, false
		}
		if unclearWhy == "" {
			unclearWhy = "presigned query timestamp distance unclear"
		}
		s.noteUnclear(fieldPath, unclearWhy)
	}
	s.addField(fieldPath, "presigned")
	return handled, true
}

func (s *dynamicEvalState) evalQueryDiffs(
	m *models.Mock,
	_ string,
	liveQuery url.Values,
	queryDiffs []strictField,
	urlNoise []*regexp.Regexp,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	// Refuse a lone cloud signing signature (AWS X-Amz-Signature or GCS
	// X-Goog-Signature) without accompanying signing parameters. Plain "sig"
	// without SAS companions is judged by dynamicval like any other parameter.
	hasSigParam := false
	hasSigningPair := hasPresignedQueryParams(liveQuery)
	for _, f := range queryDiffs {
		lp := strings.ToLower(f.diff.Path)
		if lp == "query.x-amz-signature" || lp == "query.x-goog-signature" {
			hasSigParam = true
			break
		}
	}
	if hasSigParam && !hasSigningPair {
		return s.refuse(refuseDynamicValDifferent, "query.signature")
	}
	_, recQuery := recordedStrictURL(m)
	var handledSigning map[string]bool
	if hasSigningPair && hasPresignedQueryParams(recQuery) {
		var ok bool
		handledSigning, ok = s.evalPresignedQuerySubset("query", recQuery, liveQuery, opts)
		if !ok {
			return false
		}
	}
	var handledPartDate map[string]bool
	if recPart, rKeys, rOK := extractPartitionedDateTuple(recQuery); rOK {
		if livePart, lKeys, lOK := extractPartitionedDateTuple(liveQuery); lOK && sameStringBoolSet(rKeys, lKeys) && recPart != livePart {
			for _, f := range queryDiffs {
				qKey := strings.TrimPrefix(f.diff.Path, "query.")
				if !rKeys[qKey] {
					continue
				}
				if len(m.Noise) > 0 && noiseHasURLLiteral(m.Noise, f.diff.Expected) && !redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionQueryParam, Name: qKey}, f.diff.Expected, f.diff.Actual) {
					if s.allowUnclear && !provenswitch.On() && !hasURLRedaction() && !opts.MockReplay {
						s.noteMaskedURLUnclear(f.diff.Path)
						continue
					}
					return s.refuse(refuseDynamicValDifferent, f.diff.Path)
				}
				if urlNoiseClassMismatch(urlNoise, f.diff.Expected, f.diff.Actual) {
					return s.refuse(refuseDynamicValDifferent, f.diff.Path)
				}
			}
			if !s.evalValuePair("query.date", recPart, livePart, opts, bindings) {
				return false
			}
			handledPartDate = rKeys
		}
	}
	for _, f := range queryDiffs {
		lp := strings.ToLower(f.diff.Path)
		qKey := strings.TrimPrefix(f.diff.Path, "query.")
		if handledPartDate[qKey] {
			continue
		}
		if len(handledSigning) > 0 && (handledSigning[strings.ToLower(qKey)] ||
			(handledSigning["x-amz-credential"] && strings.HasPrefix(lp, "query.x-amz-credential.")) ||
			(handledSigning["x-goog-credential"] && strings.HasPrefix(lp, "query.x-goog-credential."))) {
			s.addField(f.diff.Path, f.diff.Expected)
			continue
		}
		if lp == "query.x-amz-signature" ||
			strings.HasPrefix(lp, "query.x-amz-credential.") ||
			lp == "query.x-amz-credential" ||
			lp == "query.x-amz-expires" ||
			lp == "query.x-amz-algorithm" ||
			lp == "query.x-amz-signedheaders" ||
			lp == "query.x-goog-signature" ||
			strings.HasPrefix(lp, "query.x-goog-credential.") ||
			lp == "query.x-goog-credential" ||
			lp == "query.x-goog-expires" ||
			lp == "query.x-goog-algorithm" ||
			lp == "query.x-goog-signedheaders" ||
			lp == "query.skoid" ||
			lp == "query.sktid" {
			return s.refuse(refuseDynamicValDifferent, f.diff.Path)
		}
		recVals := recQuery[qKey]
		liveVals := liveQuery[qKey]
		if len(recVals) > 0 || len(liveVals) > 0 {
			if len(recVals) != len(liveVals) {
				if s.marks.strictKnownActive && s.learnedMarkAllowsDiff(f.diff.Path, f.diff.Expected, f.diff.Actual) {
					if hasOverlapTextValue(f.diff.Expected) || hasOverlapTextValue(f.diff.Actual) {
						s.hasOverlapText = true
					}
					s.noteMarkedNoiseExcuse(f.diff.Path)
					continue
				}
				return s.refuse(refuseItemCount, f.diff.Path)
			}
			if len(recVals) > 1 {
				if !s.evalMultiValueQueryParam(f.diff.Path, recVals, liveVals, urlNoise, opts, bindings) {
					return false
				}
				continue
			}
		}
		if len(m.Noise) > 0 && noiseHasURLLiteral(m.Noise, f.diff.Expected) && !redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionQueryParam, Name: qKey}, f.diff.Expected, f.diff.Actual) {
			if s.allowUnclear && !provenswitch.On() && !hasURLRedaction() && !opts.MockReplay {
				s.noteMaskedURLUnclear(f.diff.Path)
				continue
			}
			return s.refuse(refuseDynamicValDifferent, f.diff.Path)
		}
		if urlNoiseClassMismatch(urlNoise, f.diff.Expected, f.diff.Actual) {
			return s.refuse(refuseDynamicValDifferent, f.diff.Path)
		}
		if s.marks.strictKnownActive && s.learnedMarkAllowsDiff(f.diff.Path, f.diff.Expected, f.diff.Actual) {
			if hasOverlapTextValue(f.diff.Expected) || hasOverlapTextValue(f.diff.Actual) {
				s.hasOverlapText = true
			}
			s.noteMarkedNoiseExcuse(f.diff.Path)
			continue
		}
		if isStandaloneBareDayParam(qKey, recVals, liveVals, recQuery, liveQuery) {
			return s.refuse(refuseDynamicValDifferent, f.diff.Path)
		}
		if strings.Contains(f.diff.Expected, "/") && strings.Contains(f.diff.Actual, "/") &&
			!s.shouldEvalSlashValueWhole(f.diff.Path, f.diff.Expected, f.diff.Actual, opts, bindings) &&
			!isOpaqueCursorQueryPair(qKey, f.diff.Expected, f.diff.Actual, opts) {
			if !s.evalPathSegmentsAt(s.ctx, f.diff.Path, f.diff.Expected, f.diff.Actual, nil, opts, bindings) {
				return false
			}
			continue
		}
		prevUnclearInQuery := s.unclearInQuery
		okVal := s.evalValuePair(f.diff.Path, f.diff.Expected, f.diff.Actual, opts, bindings)
		if (!okVal || (!prevUnclearInQuery && s.unclearInQuery)) &&
			len(queryDiffs) == 1 && s.allowUnclear && !hasSigParam && len(liveQuery[qKey]) == 1 &&
			isOpaqueCursorQueryPair(qKey, f.diff.Expected, f.diff.Actual, opts) {
			s.refusalReason = refuseNone
			s.refusalPlace = ""
			s.unclearInQuery = prevUnclearInQuery
			s.queryCursorDiff = true
			s.queryCursorParam = qKey
			s.queryCursorLiveVal = f.diff.Actual
			if !okVal {
				s.noteUnclearKindMovedPath(f.diff.Path, "opaque cursor parameter differs", dynamicval.KindNone, false, false)
				s.addField(f.diff.Path, f.diff.Expected)
			}
			continue
		}
		if !okVal {
			if len(queryDiffs) == 1 && s.piiMaskSlotsLeft > 0 && !hasSigParam && f.diff.Expected != "" && f.diff.Actual != "" && len(liveQuery[qKey]) == 1 &&
				s.piiMaskedURLSlotProvenPair(nil, -1, qKey, f.diff.Expected, f.diff.Actual) {
				s.piiMaskSlotsLeft--
				s.refusalReason = refuseNone
				s.refusalPlace = ""
				s.noteUnclear(f.diff.Path, "PII-masked query parameter differs")
				s.addField(f.diff.Path, f.diff.Expected)
				continue
			}
			return false
		}
	}
	return true
}

// piiMaskedURLSlotProven reports whether a differing URL query value (when
// queryKey != "") or path segment (when queryKey == "") is proven masked on
// s.mock.
func (s *dynamicEvalState) piiMaskedURLSlotProven(k *strictKnown, queryKey, recVal string) bool {
	return s.piiMaskedURLSlotProvenPair(k, -1, queryKey, recVal, "")
}

// piiMaskedURLSlotProvenPair delegates URL path/query proof checks to
// httpMaskedURLSlotProven so dynamic-val and strict-masked-path enforce the
// exact same per-slot proof rules.
func (s *dynamicEvalState) piiMaskedURLSlotProvenPair(k *strictKnown, segIdx int, queryKey, recVal, liveVal string) bool {
	if s.mock == nil || recVal == "" {
		return false
	}
	var nc *util.NoiseChecker
	if k != nil && k.values != nil {
		nc = k.values
	}
	site := URLRedactionSite{Kind: URLRedactionPathSegment}
	if strings.TrimSpace(queryKey) != "" {
		site = URLRedactionSite{Kind: URLRedactionQueryParam, Name: queryKey}
	}
	return httpMaskedURLSlotProven(s.mock, s.deliveredFakes, s.recMock != nil, nc, site, segIdx, queryKey, recVal, liveVal)
}

// urlNoiseClassMismatch reports whether any user-configured URL regex noise
// entry matches one side of a differing URL segment or query value and not the
// other (e.g. recorded ord_<hex> vs live inv_<hex> or cus_<tok>), ensuring
// dynamic matching never widens past explicit keploy.yml URL noise classes.
func urlNoiseClassMismatch(urlNoise []*regexp.Regexp, recVal, liveVal string) bool {
	if len(urlNoise) == 0 || recVal == liveVal {
		return false
	}
	for _, re := range urlNoise {
		if re == nil {
			continue
		}
		if re.MatchString(recVal) != re.MatchString(liveVal) {
			return true
		}
	}
	return false
}

// evalMultiValueQueryParam validates repeated query parameter slices strictly:
// exact multiset cancellation first (preserving duplicate counts so id=1,1,2 vs
// id=1,2,2 reduces to 1 vs 2 and is refused), then per-element dynamic check on
// the remaining unmatched values.
func (s *dynamicEvalState) evalMultiValueQueryParam(
	fieldPath string,
	recVals, liveVals []string,
	urlNoise []*regexp.Regexp,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	if len(recVals) != len(liveVals) {
		return s.refuse(refuseItemCount, fieldPath)
	}
	liveCount := make(map[string]int, len(liveVals))
	for _, v := range liveVals {
		liveCount[v]++
	}
	recRem := make([]string, 0, len(recVals))
	for _, rv := range recVals {
		if liveCount[rv] > 0 {
			liveCount[rv]--
			continue
		}
		recRem = append(recRem, rv)
	}
	recCount := make(map[string]int, len(recVals))
	for _, v := range recVals {
		recCount[v]++
	}
	liveRem := make([]string, 0, len(liveVals))
	for _, lv := range liveVals {
		if recCount[lv] > 0 {
			recCount[lv]--
			continue
		}
		liveRem = append(liveRem, lv)
	}
	if len(recRem) == 0 && len(liveRem) == 0 {
		return true
	}
	if len(recRem) != len(liveRem) {
		return s.refuse(refuseItemCount, fieldPath)
	}
	if len(recRem) == 1 {
		if urlNoiseClassMismatch(urlNoise, recRem[0], liveRem[0]) {
			return s.refuse(refuseDynamicValDifferent, fieldPath)
		}
		if sameURLNoiseClass(urlNoise, recRem[0], liveRem[0]) {
			s.addField(fieldPath, recRem[0])
			return true
		}
		if len(recVals) > 1 && isRandomCodePairForMultiQuery(recRem[0], liveRem[0]) {
			prevUQ := s.unclearInQuery
			ok := s.evalValuePair(fieldPath, recRem[0], liveRem[0], opts, bindings)
			if ok && !prevUQ {
				s.unclearInQuery = false
			}
			return ok
		}
		return s.evalValuePair(fieldPath, recRem[0], liveRem[0], opts, bindings)
	}
	bothHavePlainWord := stringSliceHasPlainWord(recRem) && stringSliceHasPlainWord(liveRem)
	canceled := func() bool { return s.ctx != nil && s.ctx.Err() != nil }
	matchedEdges, status := matchBipartiteOutcomes(len(recRem), len(liveRem), func(ri, lj int) dynMatchOutcome {
		if urlNoiseClassMismatch(urlNoise, recRem[ri], liveRem[lj]) {
			return dynMatchOutcome{}
		}
		if sameURLNoiseClass(urlNoise, recRem[ri], liveRem[lj]) {
			return dynMatchOutcome{matched: true, liveIdx: lj, dynDiffs: 1}
		}
		rWord := isPlainWordForListPairing(recRem[ri])
		lWord := isPlainWordForListPairing(liveRem[lj])
		crossPair := rWord != lWord
		if bothHavePlainWord && crossPair {
			return dynMatchOutcome{}
		}
		probe := &dynamicEvalState{
			ctx:             s.ctx,
			recMock:         s.recMock,
			allowUnclear:    s.allowUnclear,
			inPairProbe:     true,
			inNestedText:    s.inNestedText,
			nestedJSONDepth: s.nestedJSONDepth,
		}
		if !probe.evalValuePair(fieldPath, recRem[ri], liveRem[lj], opts, bindings) || probe.unclearInQuery {
			return dynMatchOutcome{}
		}
		return dynMatchOutcome{
			matched:            true,
			liveIdx:            lj,
			rememberedHits:     probe.boundHits,
			anyUnclear:         probe.anyUnclear,
			plainWordCrossPair: crossPair,
			dynDiffs:           len(probe.fields),
		}
	}, canceled)
	if status == bipartiteBudget {
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(fieldPath, "multi-value query comparison budget reached")
	}
	if status != bipartiteMatched {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	for ri := range recRem {
		lj := matchedEdges[ri].liveIdx
		if sameURLNoiseClass(urlNoise, recRem[ri], liveRem[lj]) {
			s.addField(fieldPath, recRem[ri])
			continue
		}
		if !s.evalValuePair(fieldPath, recRem[ri], liveRem[lj], opts, bindings) {
			return false
		}
	}
	return true
}

func sameURLNoiseClass(urlNoise []*regexp.Regexp, recVal, liveVal string) bool {
	if len(urlNoise) == 0 || recVal == liveVal {
		return false
	}
	for _, re := range urlNoise {
		if re != nil && re.MatchString(recVal) && re.MatchString(liveVal) {
			return true
		}
	}
	return false
}

func (s *dynamicEvalState) evalPathSegmentsWithKnown(ctx context.Context, recPath, livePath string, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	return s.evalPathSegmentsAt(ctx, "path", recPath, livePath, k, opts, bindings)
}

func (s *dynamicEvalState) evalPathSegmentsAt(ctx context.Context, fieldPath, recPath, livePath string, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	recSegs := strings.Split(recPath, "/")
	liveSegs := strings.Split(livePath, "/")
	if len(recSegs) != len(liveSegs) {
		return s.refuse(refusePathShape, fieldPath)
	}
	var recURLPath, liveURLPath urlPath
	var read pathReadings
	if k != nil {
		recURLPath = k.urlPathOf(recPath)
		liveURLPath = k.urlPathOf(livePath)
		read = k.pathReadings(recURLPath)
	}
	if k != nil && urlNoiseClassMismatch(k.n.url, recPath, livePath) {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	totalPathDiffs := 0
	for i := range recSegs {
		if recSegs[i] != liveSegs[i] {
			totalPathDiffs++
		}
	}
	matchedAny := false
	segOpts := opts
	segOpts.CutPiece = true
	segIdx := -1
	for i := 0; i < len(recSegs); i++ {
		if recSegs[i] != "" {
			segIdx++
		}
		if runLen, recDate, liveDate, isHourly, ok := matchDatedFolderRun(recSegs, liveSegs, i); ok {
			if k != nil {
				for j := 0; j < runLen; j++ {
					if recSegs[i+j] == liveSegs[i+j] {
						continue
					}
					if len(k.mockNoise) > 0 && noiseHasURLLiteral(k.mockNoise, recSegs[i+j]) &&
						!redactedURLValueMatches(k.mockNoise, URLRedactionSite{Kind: URLRedactionPathSegment}, recSegs[i+j], liveSegs[i+j]) {
						return s.refuse(refuseDynamicValDifferent, fieldPath)
					}
					if urlNoiseClassMismatch(k.n.url, recSegs[i+j], liveSegs[i+j]) {
						return s.refuse(refuseDynamicValDifferent, fieldPath)
					}
				}
			}
			if isHourly {
				if !s.evalHourlyFolderPair(fieldPath+".date", recDate, liveDate, segOpts) {
					return false
				}
			} else if !s.evalValuePair(fieldPath+".date", recDate, liveDate, segOpts, bindings) {
				return false
			}
			matchedAny = true
			for j := 1; j < runLen; j++ {
				if recSegs[i+j] != "" {
					segIdx++
				}
			}
			i += runLen - 1
			continue
		}
		if runLen, recDate, liveDate, ok := matchPartitionedDatePathRun(recSegs, liveSegs, i); ok {
			if k != nil {
				for j := 0; j < runLen; j++ {
					if recSegs[i+j] == liveSegs[i+j] {
						continue
					}
					if len(k.mockNoise) > 0 && noiseHasURLLiteral(k.mockNoise, recSegs[i+j]) &&
						!redactedURLValueMatches(k.mockNoise, URLRedactionSite{Kind: URLRedactionPathSegment}, recSegs[i+j], liveSegs[i+j]) {
						return s.refuse(refuseDynamicValDifferent, fieldPath)
					}
					if urlNoiseClassMismatch(k.n.url, recSegs[i+j], liveSegs[i+j]) {
						return s.refuse(refuseDynamicValDifferent, fieldPath)
					}
				}
			}
			if !s.evalValuePair(fieldPath+".date", recDate, liveDate, segOpts, bindings) {
				return false
			}
			matchedAny = true
			for j := 1; j < runLen; j++ {
				if recSegs[i+j] != "" {
					segIdx++
				}
			}
			i += runLen - 1
			continue
		}
		if recSegs[i] == liveSegs[i] {
			continue
		}
		if recSegs[i] == "" || liveSegs[i] == "" {
			return s.refuse(refusePathShape, fieldPath)
		}
		if _, envOK := envrewrite.MatchValue(ctx, recSegs[i], liveSegs[i]); envOK {
			matchedAny = true
			continue
		}
		if k != nil && len(k.clocks) == 0 && segIdx >= 0 && segIdx < len(recURLPath.segs) && segIdx < len(liveURLPath.segs) {
			if k.segmentMayDiffer(segIdx, recURLPath, liveURLPath, read) {
				matchedAny = true
				continue
			}
		}
		if k != nil && len(k.mockNoise) > 0 && noiseHasURLLiteral(k.mockNoise, recSegs[i]) && !redactedURLValueMatches(k.mockNoise, URLRedactionSite{Kind: URLRedactionPathSegment}, recSegs[i], liveSegs[i]) {
			if s.allowUnclear && !provenswitch.On() && !hasURLRedaction() && !opts.MockReplay {
				s.noteMaskedURLUnclear(fieldPath)
				matchedAny = true
				continue
			}
			return s.refuse(refuseDynamicValDifferent, fieldPath)
		}
		if k != nil && urlNoiseClassMismatch(k.n.url, recSegs[i], liveSegs[i]) {
			return s.refuse(refuseDynamicValDifferent, fieldPath)
		}
		if isAfterDateFolderSegment(recSegs, i) && isAllASCIIDigits(recSegs[i]) && isAllASCIIDigits(liveSegs[i]) && len(recSegs[i]) == 2 && len(liveSegs[i]) == 2 {
			return s.refuse(refuseDynamicValDifferent, fieldPath)
		}
		if s.deliveredFakes != nil && s.deliveredFakes.MatchDiff(recSegs[i], liveSegs[i], s.recMock) {
			s.addField(fieldPath, recSegs[i])
			matchedAny = true
			continue
		}
		prevR5Field := s.rule5FieldOverride
		if fieldPath == "path" && segIdx >= 0 {
			s.rule5FieldOverride = "path." + strconv.Itoa(segIdx)
		}
		segOK := s.evalDynamicSegment(fieldPath, recSegs[i], liveSegs[i], segOpts, bindings)
		s.rule5FieldOverride = prevR5Field
		if !segOK {
			if k != nil && totalPathDiffs == 1 && s.piiMaskSlotsLeft > 0 &&
				s.piiMaskedURLSlotProvenPair(k, segIdx, "", recSegs[i], liveSegs[i]) {
				s.piiMaskSlotsLeft--
				s.refusalReason = refuseNone
				s.refusalPlace = ""
				s.noteUnclear(fieldPath, "PII-masked path segment differs")
				s.addField(fieldPath, recSegs[i])
				matchedAny = true
				continue
			}
			return false
		}
		matchedAny = true
	}
	return matchedAny
}

func isAfterDateFolderSegment(segs []string, idx int) bool {
	if idx >= 1 && len(segs[idx-1]) == 10 && segs[idx-1][4] == '-' && segs[idx-1][7] == '-' {
		if _, err := time.Parse("2006-01-02", segs[idx-1]); err == nil {
			return true
		}
	}
	if idx >= 3 {
		if y, okY := parseDateFolderUint(segs[idx-3], 4, 4, 1970, 2100); okY {
			if mo, okM := parseDateFolderUint(segs[idx-2], 1, 2, 1, 12); okM {
				if d, okD := parseDateFolderUint(segs[idx-1], 1, 2, 1, 31); okD && isValidCalendarDate(y, mo, d) {
					return true
				}
			}
		}
	}
	return false
}

func parseDateFolderUint(s string, minLen, maxLen, lo, hi int) (int, bool) {
	if len(s) < minLen || len(s) > maxLen {
		return 0, false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	if v < lo || v > hi {
		return 0, false
	}
	return v, true
}

func isValidCalendarDate(y, mo, d int) bool {
	if y < 1970 || y > 2100 || mo < 1 || mo > 12 || d < 1 {
		return false
	}
	t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
	return t.Year() == y && int(t.Month()) == mo && t.Day() == d
}

// datedFolderRunLen returns the length of a single-side dated/hourly folder
// run starting at idx (YYYY/MM/DD/HH, YYYY/MM/DD, YYYY/MM, or YYYY-MM-DD/HH)
// for route-shape bucketing in dynSegBucketKey.
func datedFolderRunLen(segs []string, idx int) int {
	if idx+1 >= len(segs) {
		return 0
	}
	if len(segs[idx]) == 10 && segs[idx][4] == '-' && segs[idx][7] == '-' {
		if _, err := time.Parse("2006-01-02", segs[idx]); err == nil {
			if _, okH := parseDateFolderUint(segs[idx+1], 2, 2, 0, 23); okH {
				return 2
			}
		}
		return 0
	}
	y, okY := parseDateFolderUint(segs[idx], 4, 4, 1970, 2100)
	if !okY {
		return 0
	}
	mo, okM := parseDateFolderUint(segs[idx+1], 1, 2, 1, 12)
	if !okM {
		return 0
	}
	if idx+2 < len(segs) {
		if d, okD := parseDateFolderUint(segs[idx+2], 1, 2, 1, 31); okD && isValidCalendarDate(y, mo, d) {
			if idx+3 < len(segs) {
				if _, okH := parseDateFolderUint(segs[idx+3], 2, 2, 0, 23); okH {
					return 4
				}
			}
			return 3
		}
	}
	return 2
}

// matchDatedFolderRun joins adjacent YYYY/MM/DD/HH (4 segments, when the 2-digit
// hour 00..23 differs), YYYY-MM-DD/HH (2 segments, when the 2-digit hour 00..23
// differs), YYYY/MM/DD (3 segments), or YYYY/MM (2 segments) numeric path
// segments starting at idx when at least one segment differs, handing the
// joined piece to the clock/date judge rather than judging isolated integers.
func matchDatedFolderRun(recSegs, liveSegs []string, idx int) (int, string, string, bool, bool) {
	if idx+1 >= len(recSegs) || idx+1 >= len(liveSegs) {
		return 0, "", "", false, false
	}
	// ISO date + 2-digit hour folder: YYYY-MM-DD/HH (when hour differs).
	if len(recSegs[idx]) == 10 && len(liveSegs[idx]) == 10 &&
		recSegs[idx][4] == '-' && recSegs[idx][7] == '-' &&
		liveSegs[idx][4] == '-' && liveSegs[idx][7] == '-' {
		rt, rErr := time.Parse("2006-01-02", recSegs[idx])
		lt, lErr := time.Parse("2006-01-02", liveSegs[idx])
		if rErr == nil && lErr == nil {
			rh, rHOK := parseDateFolderUint(recSegs[idx+1], 2, 2, 0, 23)
			lh, lHOK := parseDateFolderUint(liveSegs[idx+1], 2, 2, 0, 23)
			if rHOK && lHOK && recSegs[idx+1] != liveSegs[idx+1] {
				return 2,
					fmt.Sprintf("%04d/%02d/%02d/%02d", rt.Year(), int(rt.Month()), rt.Day(), rh),
					fmt.Sprintf("%04d/%02d/%02d/%02d", lt.Year(), int(lt.Month()), lt.Day(), lh),
					true, true
			}
		}
		return 0, "", "", false, false
	}
	ry, okRY := parseDateFolderUint(recSegs[idx], 4, 4, 1970, 2100)
	if !okRY {
		return 0, "", "", false, false
	}
	ly, okLY := parseDateFolderUint(liveSegs[idx], 4, 4, 1970, 2100)
	if !okLY {
		return 0, "", "", false, false
	}
	rm, okRM := parseDateFolderUint(recSegs[idx+1], 1, 2, 1, 12)
	if !okRM {
		return 0, "", "", false, false
	}
	lm, okLM := parseDateFolderUint(liveSegs[idx+1], 1, 2, 1, 12)
	if !okLM {
		return 0, "", "", false, false
	}
	if idx+2 < len(recSegs) && idx+2 < len(liveSegs) {
		rd, rDOK := parseDateFolderUint(recSegs[idx+2], 1, 2, 1, 31)
		ld, lDOK := parseDateFolderUint(liveSegs[idx+2], 1, 2, 1, 31)
		if rDOK && lDOK && isValidCalendarDate(ry, rm, rd) && isValidCalendarDate(ly, lm, ld) {
			if idx+3 < len(recSegs) && idx+3 < len(liveSegs) {
				rh, rHOK := parseDateFolderUint(recSegs[idx+3], 2, 2, 0, 23)
				lh, lHOK := parseDateFolderUint(liveSegs[idx+3], 2, 2, 0, 23)
				if rHOK && lHOK && recSegs[idx+3] != liveSegs[idx+3] {
					return 4,
						fmt.Sprintf("%04d/%02d/%02d/%02d", ry, rm, rd, rh),
						fmt.Sprintf("%04d/%02d/%02d/%02d", ly, lm, ld, lh),
						true, true
				}
			}
			if recSegs[idx] == liveSegs[idx] && recSegs[idx+1] == liveSegs[idx+1] && recSegs[idx+2] == liveSegs[idx+2] {
				return 0, "", "", false, false
			}
			return 3, recSegs[idx] + "/" + recSegs[idx+1] + "/" + recSegs[idx+2], liveSegs[idx] + "/" + liveSegs[idx+1] + "/" + liveSegs[idx+2], false, true
		}
	}
	if recSegs[idx] == liveSegs[idx] && recSegs[idx+1] == liveSegs[idx+1] {
		return 0, "", "", false, false
	}
	return 2, recSegs[idx] + "/" + recSegs[idx+1], liveSegs[idx] + "/" + liveSegs[idx+1], false, true
}

var hourlyFolderUTCOffsets = func() []*time.Location {
	mins := []int{
		-12 * 60, -11 * 60, -10 * 60, -(9*60 + 30), -9 * 60, -8 * 60, -7 * 60,
		-6 * 60, -5 * 60, -4 * 60, -(3*60 + 30), -3 * 60, -2 * 60, -1 * 60,
		0,
		1 * 60, 2 * 60, 3 * 60, 3*60 + 30, 4 * 60, 4*60 + 30,
		5 * 60, 5*60 + 30, 5*60 + 45, 6 * 60, 6*60 + 30, 7 * 60,
		8 * 60, 8*60 + 45, 9 * 60, 9*60 + 30, 10 * 60, 10*60 + 30,
		11 * 60, 12 * 60, 12*60 + 45, 13 * 60, 13*60 + 45, 14 * 60,
	}
	locs := make([]*time.Location, 0, len(mins))
	for _, m := range mins {
		if m == 0 {
			locs = append(locs, time.UTC)
			continue
		}
		locs = append(locs, time.FixedZone("", m*60))
	}
	return locs
}()

// evalHourlyFolderPair judges a joined YYYY/MM/DD/HH hourly path folder pair by
// comparing whole hour steps relative to each side's truncated clock hour
// ("this hour" = 0, "last hour" = -1) in one consistent time zone, never with
// a wide minute tolerance.
func (s *dynamicEvalState) evalHourlyFolderPair(fieldPath, recDate, liveDate string, opts dynamicval.Options) bool {
	if opts.MockReplay || opts.RecordedAt.IsZero() {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	recH, err1 := time.Parse("2006/01/02/15", recDate)
	liveH, err2 := time.Parse("2006/01/02/15", liveDate)
	if err1 != nil || err2 != nil {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	truncHour := func(t time.Time) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.UTC)
	}
	exactZones := []*time.Location{time.UTC}
	if time.Local != nil && time.Local != time.UTC {
		exactZones = append(exactZones, time.Local)
	}
	if loc := opts.RecordedAt.Location(); loc != nil && loc != time.UTC && loc != time.Local {
		exactZones = append(exactZones, loc)
	}
	if loc := now.Location(); loc != nil && loc != time.UTC && loc != time.Local && loc != opts.RecordedAt.Location() {
		exactZones = append(exactZones, loc)
	}

	// 1. Current hour ("this hour" = 0 whole hours before clock on both sides)
	//    in exact zones, or exact cross-zone clock distance via the shared
	//    dynamicval helper (UTC<->local, covering hour0/hour1/hour3 paths).
	matched := false
	exactTZ := false
	for _, loc := range exactZones {
		rClk := truncHour(opts.RecordedAt.In(loc))
		lClk := truncHour(now.In(loc))
		if recH.Equal(rClk) && liveH.Equal(lClk) {
			matched = true
			exactTZ = true
			break
		}
	}
	if !matched && (opts.IsKnownValue == nil || !opts.IsKnownValue(liveDate)) {
		if sameClockDistanceAcrossZonesHTTP(recDate, opts.RecordedAt, liveDate, now) {
			matched = true
			exactTZ = true
		}
	}
	if !matched {
		for _, loc := range hourlyFolderUTCOffsets {
			if loc == time.UTC {
				continue
			}
			rClk := truncHour(opts.RecordedAt.In(loc))
			lClk := truncHour(now.In(loc))
			if recH.Equal(rClk) && liveH.Equal(lClk) {
				matched = true
				break
			}
		}
	}

	// 2. Non-zero same whole-hour step offset (e.g. previous completed hour
	//    = -1 on both sides), only when not known from inbound/recorded set
	//    and the clock hour actually moved.
	if !matched {
		isKnown := (opts.IsKnownValue != nil && (opts.IsKnownValue(recDate) || opts.IsKnownValue(liveDate))) ||
			(opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(recDate))
		if !isKnown {
			const maxOff = dynamicval.MaxRelativeTimeOffset
			for _, loc := range exactZones {
				rClk := truncHour(opts.RecordedAt.In(loc))
				lClk := truncHour(now.In(loc))
				if rClk.Equal(lClk) {
					continue
				}
				rOff := recH.Sub(rClk)
				lOff := liveH.Sub(lClk)
				if rOff == lOff && rOff >= -maxOff && rOff <= maxOff {
					matched = true
					exactTZ = true
					break
				}
			}
			if !matched {
				for _, loc := range hourlyFolderUTCOffsets {
					if loc == time.UTC {
						continue
					}
					rClk := truncHour(opts.RecordedAt.In(loc))
					lClk := truncHour(now.In(loc))
					if rClk.Equal(lClk) {
						continue
					}
					rOff := recH.Sub(rClk)
					lOff := liveH.Sub(lClk)
					if rOff == lOff && rOff >= -maxOff && rOff <= maxOff {
						matched = true
						break
					}
				}
			}
		}
	}

	if !matched {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	if opts.IndexIncomplete {
		if !s.allowUnclear {
			return false
		}
		s.noteUnclearKindMoved(fieldPath, "origin index is incomplete", dynamicval.KindTimestamp, true)
	}
	s.addTimeField(fieldPath, recDate, liveDate, exactTZ)
	return true
}

// evalDynamicSegment matches a single path segment or filename, supporting both
// whole-segment dynamic values (/orders/<uuid>) and app-minted parts embedded
// with matching extension or prefix (/s3/<uuid>.txt, /sessions/sess:<token>,
// /logs/2026-12-24.json). Value refusals come solely from dynamicval's
// VerdictDifferent.
func (s *dynamicEvalState) evalDynamicSegment(fieldPath, recSeg, liveSeg string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if !opts.MockReplay {
		if bound, conflict := bindings.lookup(recSeg, liveSeg); conflict {
			return s.refuse(refuseDynamicValDifferent, fieldPath)
		} else if bound {
			s.boundHits++
			s.anyLiveBound = true
			if !dynamicval.IsCredentialFieldName(fieldPath) && !s.marks.allowsDiff(fieldPath, recSeg, liveSeg) {
				s.addPair(recSeg, liveSeg)
			}
			s.addField(fieldPath, recSeg)
			return true
		}
	}
	if strings.HasPrefix(recSeg, "http://") || strings.HasPrefix(recSeg, "https://") ||
		strings.HasPrefix(liveSeg, "http://") || strings.HasPrefix(liveSeg, "https://") {
		return s.evalURLValue(fieldPath, recSeg, liveSeg, opts, bindings)
	}
	if rPre, rTS, rSuf, ok1 := parseDelimitedEmbeddedTimestampKey(recSeg); ok1 {
		if lPre, lTS, lSuf, ok2 := parseDelimitedEmbeddedTimestampKey(liveSeg); ok2 && rPre == lPre && rSuf == lSuf {
			if (opts.IsKnownValue == nil || (!opts.IsKnownValue(liveSeg) && !opts.IsKnownValue(lTS))) &&
				embeddedTimestampMatchesClock(fieldPath, rTS, lTS, opts) {
				s.addTimeField(fieldPath, recSeg, liveSeg, true)
				return true
			}
			return s.refuse(refuseDynamicValDifferent, fieldPath)
		}
	}
	if !opts.IndexIncomplete && compositeFixedWordMismatch(recSeg, liveSeg) {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	if recTmpl, recParts := extractCompositeDynamicParts(recSeg); len(recParts) >= 2 {
		if liveTmpl, liveParts := extractCompositeDynamicParts(liveSeg); liveTmpl == recTmpl && len(liveParts) == len(recParts) {
			partOpts := opts
			partOpts.FieldName = fieldPath
			partOpts.CutPiece = true
			allApproved := true
			anyDiff := false
			for i := range recParts {
				if recParts[i] == liveParts[i] {
					continue
				}
				anyDiff = true
				if !opts.MockReplay && isAppMintedIDToken(recParts[i]) && isAppMintedIDToken(liveParts[i]) {
					bound, conflict := bindings.lookup(recParts[i], liveParts[i])
					if conflict {
						return s.refuse(refuseDynamicValDifferent, fieldPath)
					}
					if bound {
						continue
					}
				}
				v, _, _ := dynamicval.MatchValueVerdict(recParts[i], liveParts[i], partOpts)
				if v != dynamicval.VerdictAppMinted {
					allApproved = false
					break
				}
			}
			if anyDiff && allApproved {
				for i := range recParts {
					if recParts[i] == liveParts[i] {
						continue
					}
					if !s.evalValuePair(fieldPath, recParts[i], liveParts[i], opts, bindings) {
						return false
					}
				}
				if !dynamicval.IsCredentialFieldName(fieldPath) && !s.marks.allowsDiff(fieldPath, recSeg, liveSeg) {
					s.addPair(recSeg, liveSeg)
				}
				return true
			}
		}
	}
	fullOpts := opts
	fullOpts.FieldName = fieldPath
	fullOpts.CutPiece = true
	fullVerdict, _, _ := dynamicval.MatchValueVerdict(recSeg, liveSeg, fullOpts)
	if fullVerdict == dynamicval.VerdictDifferent {
		if v, isCal := matchHTTPDatedPathSegment(recSeg, liveSeg, fullOpts); isCal {
			switch v {
			case dynamicval.VerdictAppMinted:
				s.addTimeField(fieldPath, recSeg, liveSeg, true)
				return true
			case dynamicval.VerdictUnclear:
				if s.allowUnclear {
					s.noteUnclearKindMoved(fieldPath, "origin index is incomplete", dynamicval.KindTimestamp, true)
					s.addTimeField(fieldPath, recSeg, liveSeg, true)
					return true
				}
				return false
			}
		}
		if rPre, _, rSuf, ok1 := parseDelimitedEmbeddedDateKey(recSeg); ok1 {
			if lPre, lISO, lSuf, ok2 := parseDelimitedEmbeddedDateKey(liveSeg); ok2 && rPre == lPre && rSuf == lSuf {
				if opts.IsKnownValue == nil || (!opts.IsKnownValue(liveSeg) && !opts.IsKnownValue(lISO)) {
					if moved, exactTZ := isMovedClockTimePairExact(fieldPath, recSeg, liveSeg, opts); moved && exactTZ {
						s.addTimeField(fieldPath, recSeg, liveSeg, true)
						return true
					}
				}
			}
		}
		if !opts.MockReplay && !liveClockTokenKnownFromOutside(liveSeg, opts) &&
			sameClockDistanceAcrossZonesHTTP(recSeg, opts.RecordedAt, liveSeg, opts.Now) {
			s.addTimeField(fieldPath, recSeg, liveSeg, true)
			return true
		}
		if opts.IsKnownRecordedValue != nil &&
			(opts.IsKnownValue == nil || !opts.IsKnownValue(liveSeg)) &&
			isDateOrTimestampLikePair(recSeg, liveSeg) {
			if moved, exactTZ := isMovedClockTimePairExact(fieldPath, recSeg, liveSeg, opts); moved && exactTZ {
				s.addTimeField(fieldPath, recSeg, liveSeg, true)
				return true
			}
		}
		if s.isWrite && s.allowUnclear && !s.pathMarkedByNoise && isAllASCIIDigits(recSeg) && isAllASCIIDigits(liveSeg) &&
			(opts.IsKnownValue == nil || !opts.IsKnownValue(liveSeg)) &&
			(opts.IsKnownRecordedValue == nil || !opts.IsKnownRecordedValue(liveSeg)) {
			s.noteUnclearKindMovedPath(fieldPath, "write path number differed", dynamicval.KindNone, false, true)
			s.writePathDigitsDiff = true
			s.addField(fieldPath, recSeg)
			return true
		}
		if recCore, liveCore, stripped := stripMatchingSegmentAffixes(recSeg, liveSeg); stripped &&
			recCore != "" && liveCore != "" && recCore != liveCore &&
			isAppMintedIDToken(recCore) && isAppMintedIDToken(liveCore) {
			coreBound, coreConflict := bindings.lookup(recCore, liveCore)
			if coreConflict {
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
			coreVerdict, _, _ := dynamicval.MatchValueVerdict(recCore, liveCore, fullOpts)
			if coreBound || coreVerdict == dynamicval.VerdictAppMinted {
				pairsBefore := len(s.pairs)
				if !s.evalValuePair(fieldPath, recCore, liveCore, opts, bindings) {
					return false
				}
				if len(s.pairs) > pairsBefore && !dynamicval.IsCredentialFieldName(fieldPath) {
					s.addPair(recSeg, liveSeg)
				}
				return true
			}
		}
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	if fullVerdict == dynamicval.VerdictAppMinted || fullVerdict == dynamicval.VerdictUnclear {
		recCore, liveCore, stripped := stripMatchingSegmentAffixes(recSeg, liveSeg)
		if stripped && recCore != "" && liveCore != "" && recCore != liveCore {
			coreBound, coreConflict := bindings.lookup(recCore, liveCore)
			if coreConflict {
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
			coreVerdict, _, _ := dynamicval.MatchValueVerdict(recCore, liveCore, fullOpts)
			if coreBound || coreVerdict == dynamicval.VerdictAppMinted {
				pairsBefore := len(s.pairs)
				if !s.evalValuePair(fieldPath, recCore, liveCore, opts, bindings) {
					return false
				}
				if len(s.pairs) > pairsBefore && !dynamicval.IsCredentialFieldName(fieldPath) {
					s.addPair(recSeg, liveSeg)
				}
				return true
			}
		}
	}
	return s.evalValuePair(fieldPath, recSeg, liveSeg, opts, bindings)
}

func (s *dynamicEvalState) evalURLValue(fieldPath, recURL, liveURL string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	ru, rerr := url.Parse(recURL)
	lu, lerr := url.Parse(liveURL)
	if rerr != nil || lerr != nil || ru.Scheme == "" || ru.Host == "" || lu.Scheme == "" || lu.Host == "" {
		// Unparseable URL string (for example a chat message starting with a
		// URL followed by a newline) is judged as plain text via dynamicval.
		return s.evalUnparseableURLAsText(fieldPath, recURL, liveURL, opts, bindings)
	}
	if ru.Scheme != lu.Scheme || ru.Opaque != lu.Opaque {
		return s.refuse(refusePathShape, fieldPath)
	}
	matchedAny := false
	pieceOpts := opts
	pieceOpts.CutPiece = true
	if (ru.User == nil) != (lu.User == nil) {
		return s.refuse(refuseMissingOrExtraKey, fieldPath+".user")
	}
	if ru.User != nil && ru.User.String() != lu.User.String() {
		if !s.evalValuePair(fieldPath+".user", ru.User.String(), lu.User.String(), pieceOpts, bindings) {
			return false
		}
		matchedAny = true
	}
	if ru.Host != lu.Host {
		if !s.allowUnclear || opts.MockReplay {
			return false
		}
		rh, lh := ru.Hostname(), lu.Hostname()
		if v, isAddr := dynamicval.MatchCallerAddrVerdict(rh, lh); isAddr {
			if v == dynamicval.VerdictDifferent {
				return s.refuse(refuseDynamicValDifferent, fieldPath+".host")
			}
			if uv, _, _ := dynamicval.MatchFieldValueVerdict(fieldPath, recURL, liveURL, opts); uv == dynamicval.VerdictDifferent {
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
		} else {
			if v, _, _ := dynamicval.MatchFieldValueVerdict(fieldPath, recURL, liveURL, opts); v == dynamicval.VerdictDifferent {
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
			if !samePortPrivateIPv4(ru.Host, lu.Host) &&
				rh != lh &&
				(!isPrivateOrLoopbackIPv4(rh) || !isPrivateOrLoopbackIPv4(lh)) {
				if hv, _, _ := dynamicval.MatchFieldValueVerdict(fieldPath+".host", rh, lh, pieceOpts); hv == dynamicval.VerdictDifferent {
					return s.refuse(refuseDynamicValDifferent, fieldPath+".host")
				}
				if urlHostLabelsDifferentByDynamicVal(fieldPath+".host", rh, lh, pieceOpts) {
					return s.refuse(refuseDynamicValDifferent, fieldPath+".host")
				}
			}
		}
		s.noteUnclear(fieldPath+".host", "body URL host differs")
		s.addField(fieldPath+".host", ru.Host)
		matchedAny = true
	}
	rq, rqErr := url.ParseQuery(ru.RawQuery)
	lq, lqErr := url.ParseQuery(lu.RawQuery)
	if ru.Path != lu.Path {
		if !s.evalPathSegmentsAt(s.ctx, fieldPath+".path", ru.Path, lu.Path, nil, pieceOpts, bindings) {
			return false
		}
		matchedAny = true
	}
	if rqErr != nil || lqErr != nil {
		if !s.allowUnclear {
			return false
		}
		s.noteUnclear(fieldPath+".query", "unparseable URL query")
		s.addField(fieldPath+".query", ru.RawQuery)
		matchedAny = true
	} else {
		if len(rq) != len(lq) {
			return s.refuse(refuseMissingOrExtraKey, fieldPath+".query")
		}
		if !s.evalURLQueryMap(fieldPath+".query", rq, lq, pieceOpts, bindings) {
			return false
		}
		if !mapsEqualURLValues(rq, lq) {
			matchedAny = true
		}
	}
	if ru.Fragment != lu.Fragment {
		if !s.evalURLFragment(fieldPath+".fragment", ru.Fragment, lu.Fragment, pieceOpts, bindings) {
			return false
		}
		matchedAny = true
	}
	if !matchedAny {
		s.addField(fieldPath, "reordered")
	}
	return true
}

func mapsEqualURLValues(a, b url.Values) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !slices.Equal(av, bv) {
			return false
		}
	}
	return true
}

func (s *dynamicEvalState) evalURLQueryMap(fieldPath string, rq, lq url.Values, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if len(rq) != len(lq) {
		return s.refuse(refuseMissingOrExtraKey, fieldPath)
	}
	handledSigning, ok := s.evalPresignedQuerySubset(fieldPath, rq, lq, opts)
	if !ok {
		return false
	}
	keys := make([]string, 0, len(rq))
	for k := range rq {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rv := rq[k]
		lv, exists := lq[k]
		if !exists {
			return s.refuse(refuseMissingOrExtraKey, fieldPath+"."+k)
		}
		if len(rv) != len(lv) {
			return s.refuse(refuseItemCount, fieldPath+"."+k)
		}
		if slices.Equal(rv, lv) {
			continue
		}
		lk := strings.ToLower(k)
		if handledSigning[lk] {
			continue
		}
		// Only cloud-specific signing parameters (x-amz-*, x-goog-*, skoid,
		// sktid) that actually changed without companion signing params refuse;
		// plain "sig" goes to dynamicval.
		if isStrictCloudSigningQueryKey(lk) {
			return s.refuse(refuseDynamicValDifferent, fieldPath+"."+k)
		}
		for i := range rv {
			if rv[i] == lv[i] {
				continue
			}
			if !s.evalValuePair(fieldPath+"."+k, rv[i], lv[i], opts, bindings) {
				return false
			}
		}
	}
	return true
}

func isStrictCloudSigningQueryKey(lk string) bool {
	switch lk {
	case "x-amz-signature", "x-amz-credential", "x-amz-algorithm", "x-amz-expires", "x-amz-signedheaders",
		"x-goog-signature", "x-goog-credential", "x-goog-algorithm", "x-goog-expires", "x-goog-signedheaders",
		"skoid", "sktid":
		return true
	}
	return false
}

func (s *dynamicEvalState) evalURLFragment(fieldPath, recFrag, liveFrag string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	splitFrag := func(f string) (string, string, bool) {
		if q := strings.IndexByte(f, '?'); q >= 0 {
			return f[:q], f[q+1:], true
		}
		return f, "", false
	}
	rPath, rRawQ, rHasQ := splitFrag(recFrag)
	lPath, lRawQ, lHasQ := splitFrag(liveFrag)
	if rHasQ || lHasQ || (strings.Contains(recFrag, "/") && strings.Contains(liveFrag, "/") &&
		!s.shouldEvalSlashValueWhole(fieldPath, recFrag, liveFrag, opts, bindings)) {
		if rHasQ != lHasQ {
			return s.refuse(refuseMissingOrExtraKey, fieldPath)
		}
		if rPath != lPath {
			if !s.evalPathSegmentsAt(s.ctx, fieldPath, rPath, lPath, nil, opts, bindings) {
				return false
			}
		}
		if rRawQ != lRawQ {
			rq, rerr := url.ParseQuery(rRawQ)
			lq, lerr := url.ParseQuery(lRawQ)
			if rerr != nil || lerr != nil {
				return s.markUnclear(fieldPath, "unparseable URL fragment query")
			}
			if !s.evalURLQueryMap(fieldPath+".query", rq, lq, opts, bindings) {
				return false
			}
		}
		return true
	}
	return s.evalValuePair(fieldPath, recFrag, liveFrag, opts, bindings)
}

// shouldEvalSlashValueWhole reports whether a pair of differing values that
// both contain '/' must be evaluated whole rather than split into slash path
// segments (for example Base64 signatures, slash-formatted dates, embedded
// URLs, whole-value per-test bindings, or Base64-encoded JSON/text payloads).
// Base64 binary shape is checked structurally (independent of policy guards)
// so known, earlier-answered, repeated, or denied-digest signatures are still
// evaluated whole and refused rather than split into shorter chunks.
func (s *dynamicEvalState) shouldEvalSlashValueWhole(fieldPath, recVal, liveVal string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if looksLikeSlashDate(recVal) || looksLikeSlashDate(liveVal) {
		return true
	}
	if strings.HasPrefix(recVal, "http://") || strings.HasPrefix(recVal, "https://") ||
		strings.HasPrefix(liveVal, "http://") || strings.HasPrefix(liveVal, "https://") {
		return true
	}
	if !opts.MockReplay && recVal != "" && liveVal != "" {
		if bound, conflict := bindings.lookup(recVal, liveVal); bound || (conflict && (!isBucketRepeatableRead(s.ctx) || !isHTTPBucketUnsafeFieldName(fieldPath))) {
			return true
		}
	}
	if dynamicval.IsBase64BinaryTokenShape(recVal, liveVal) {
		return true
	}
	if dynamicval.IsBase64JSONOrTextPair(recVal, liveVal) {
		return true
	}
	checkOpts := opts
	checkOpts.IndexIncomplete = false
	if v, kind, _ := dynamicval.MatchFieldValueVerdict(fieldPath, recVal, liveVal, checkOpts); v == dynamicval.VerdictAppMinted && kind != dynamicval.KindPrefixedID {
		return true
	}
	return false
}

func (s *dynamicEvalState) evalUnparseableURLAsText(fieldPath, recVal, liveVal string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if isKeyEqualsPlainNumberPair(recVal, liveVal) {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	if (!s.isWrite || s.isReadLookup) && isHTTPBucketWeekdayField(fieldPath) {
		if wdDate, okWD := s.weekdayMovedDateFor(fieldPath); okWD && httpBucketWeekdayMatchesTime(liveVal, wdDate, nil) {
			s.addTimeField(fieldPath, recVal, liveVal, true)
			return true
		}
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	if isHTTPHexEncodedJSON(recVal) || isHTTPHexEncodedJSON(liveVal) {
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	}
	verdict, kind, reason := dynamicval.MatchFieldValueVerdict(fieldPath, recVal, liveVal, opts)
	switch verdict {
	case dynamicval.VerdictDifferent:
		return s.refuse(refuseDynamicValDifferent, fieldPath)
	case dynamicval.VerdictAppMinted:
		if mocknoise.IsWHOField(fieldPath) && !s.marks.allowsDiff(fieldPath, recVal, liveVal) {
			r5Field := fieldPath
			if s.rule5FieldOverride != "" && fieldPath == "path" {
				r5Field = s.rule5FieldOverride
			}
			if httpUnclearValueRefusedByRule5(s.ctx, s.recMock, r5Field, recVal, liveVal, reason, kind) {
				s.rule5Refused = true
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
		}
		if shouldEchoDynamicKind(fieldPath, kind) && !s.marks.allowsDiff(fieldPath, recVal, liveVal) {
			s.addPair(recVal, liveVal)
		}
		if kind == dynamicval.KindTimestamp {
			if moved, exactTZ := isMovedClockTimePairExact(fieldPath, recVal, liveVal, opts); moved {
				s.addTimeField(fieldPath, recVal, liveVal, exactTZ)
			} else if same, _ := sameClockDistanceStrict(fieldPath, recVal, liveVal, opts); same {
				s.addDateOrTimeNonMovedField(fieldPath, recVal, liveVal)
			} else {
				s.hasClockMismatch = true
				s.addDateOrTimeNonMovedField(fieldPath, recVal, liveVal)
			}
		} else {
			s.addField(fieldPath, recVal)
		}
		return true
	default:
		if !s.allowUnclear {
			return false
		}
		if !s.marks.allowsDiff(fieldPath, recVal, liveVal) {
			r5Field := fieldPath
			if s.rule5FieldOverride != "" && fieldPath == "path" {
				r5Field = s.rule5FieldOverride
			}
			if httpUnclearValueRefusedByRule5(s.ctx, s.recMock, r5Field, recVal, liveVal, reason, kind) {
				s.rule5Refused = true
				return s.refuse(refuseDynamicValDifferent, fieldPath)
			}
			if isHTTPWhoEntityField(fieldPath) &&
				!httpUnclearValueIsMaskedOrRedacted(s.recMock, r5Field, recVal, liveVal) &&
				!isDateOrTimestampLikePair(recVal, liveVal) {
				if ctxDb, _ := s.ctx.Value(storeKey{}).(integrations.MockMemDb); !isHTTPBeforeFirstTest(ctxDb) {
					s.rule5Refused = true
					return s.refuse(refuseDynamicValDifferent, fieldPath)
				}
			}
		}
		if !s.inNestedText && strings.ContainsAny(recVal, " \t\r\n<>\"'") && strings.ContainsAny(liveVal, " \t\r\n<>\"'") {
			if len(recVal) <= maxDynamicTextBytes && len(liveVal) <= maxDynamicTextBytes {
				s.inNestedText = true
				ok := s.scanUnclearTextForURLsAndEchoes(fieldPath, recVal, liveVal, reason, opts, bindings)
				s.inNestedText = false
				return ok
			}
		}
		return s.markUnclear(fieldPath, reason)
	}
}

func samePortPrivateIPv4(hostA, hostB string) bool {
	splitHostPort := func(h string) (ip, port string) {
		if idx := strings.LastIndexByte(h, ':'); idx >= 0 {
			return h[:idx], h[idx+1:]
		}
		return h, ""
	}
	ipA, portA := splitHostPort(hostA)
	ipB, portB := splitHostPort(hostB)
	return portA == portB && isPrivateIPv4Literal(ipA) && isPrivateIPv4Literal(ipB)
}

func isPrivateOrLoopbackIPv4(s string) bool {
	if isPrivateIPv4Literal(s) {
		return true
	}
	parts := strings.Split(s, ".")
	if len(parts) != 4 || parts[0] != "127" {
		return false
	}
	for _, p := range parts[1:] {
		if len(p) == 0 || len(p) > 3 || !isAllDigits(p) {
			return false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 255 {
			return false
		}
	}
	return true
}

// urlHostLabelsDifferentByDynamicVal checks differing dot-separated hostname
// labels with dynamicval so static domain swaps (e.g. acme.example.com vs
// evil.example.com) are refused by dynamicval's VerdictDifferent while dynamic
// container IDs and pod names remain unclear.
func urlHostLabelsDifferentByDynamicVal(fieldPath, rh, lh string, opts dynamicval.Options) bool {
	if rh == "" || lh == "" || rh == lh {
		return false
	}
	if net.ParseIP(rh) != nil || net.ParseIP(lh) != nil {
		return false
	}
	rl := strings.Split(strings.ToLower(rh), ".")
	ll := strings.Split(strings.ToLower(lh), ".")
	if len(rl) != len(ll) {
		return false
	}
	labelField := fieldPath
	if len(rl) >= 2 {
		labelField = ""
	}
	for i := range rl {
		if rl[i] == ll[i] {
			continue
		}
		if v, _, _ := dynamicval.MatchFieldValueVerdict(labelField, rl[i], ll[i], opts); v == dynamicval.VerdictDifferent {
			return true
		}
	}
	return false
}

func isPrivateIPv4Literal(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	var oct [4]int
	for i, p := range parts {
		if len(p) == 0 || len(p) > 3 || !isAllDigits(p) {
			return false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 255 {
			return false
		}
		oct[i] = v
	}
	return oct[0] == 10 ||
		(oct[0] == 172 && oct[1] >= 16 && oct[1] <= 31) ||
		(oct[0] == 192 && oct[1] == 168)
}

func isFileExtSegment(s string, dotIdx int) bool {
	if dotIdx <= 0 || len(s)-dotIdx < 2 || len(s)-dotIdx > 6 {
		return false
	}
	if isAllDigits(s[:dotIdx]) {
		return false
	}
	ext := s[dotIdx+1:]
	switch ext {
	case "mp3", "mp4", "m4a", "3gp", "7z", "bz2", "lz4", "p12", "h264", "wma", "ogg":
		return true
	}
	if len(ext) < 2 || len(ext) > 5 {
		return false
	}
	for i := 0; i < len(ext); i++ {
		if ext[i] < 'a' || ext[i] > 'z' {
			return false
		}
	}
	return true
}

func stripMatchingFileExtensions(recSeg, liveSeg string) (recStem, liveStem string, changed bool) {
	if strings.HasPrefix(recSeg, "http://") || strings.HasPrefix(recSeg, "https://") ||
		strings.HasPrefix(liveSeg, "http://") || strings.HasPrefix(liveSeg, "https://") {
		return recSeg, liveSeg, false
	}
	r, l := recSeg, liveSeg
	for {
		ri := strings.LastIndexByte(r, '.')
		li := strings.LastIndexByte(l, '.')
		if ri <= 0 || li <= 0 {
			break
		}
		if !isFileExtSegment(r, ri) || !isFileExtSegment(l, li) || r[ri:] != l[li:] {
			break
		}
		r, l = r[:ri], l[:li]
		changed = true
	}
	return r, l, changed
}

func stripMatchingSegmentAffixes(recSeg, liveSeg string) (recCore, liveCore string, changed bool) {
	r, l, changed := stripMatchingFileExtensions(recSeg, liveSeg)
	if strings.HasPrefix(recSeg, "http://") || strings.HasPrefix(recSeg, "https://") ||
		strings.HasPrefix(liveSeg, "http://") || strings.HasPrefix(liveSeg, "https://") {
		return recSeg, liveSeg, false
	}
	// Strip matching plain-word delimiter-started suffixes (e.g. "_orders",
	// "-daily", ":v1") so embedded dates like "rate_limit_2026-12-23_orders"
	// expose their inner date core without splitting UUIDs.
	for !dynamicval.IsUUID(r) || !dynamicval.IsUUID(l) {
		strippedOne := false
		for _, sep := range []byte{'_', ':', '-'} {
			ri := strings.LastIndexByte(r, sep)
			li := strings.LastIndexByte(l, sep)
			if ri >= 6 && li >= 6 && r[ri:] == l[li:] && isLabelWord(r[ri+1:]) {
				r, l = r[:ri], l[:li]
				changed = true
				strippedOne = true
				break
			}
		}
		if !strippedOne {
			break
		}
	}
	// Strip matching alphabetic label prefixes (e.g. "sess:", "lock_", "obj-",
	// "token=", "app_events_", "rate_limit_") without splitting UUIDs that
	// happen to share an opening hex group.
	for !dynamicval.IsUUID(r) || !dynamicval.IsUUID(l) {
		strippedOne := false
		for _, sep := range []byte{':', '_', '-', '='} {
			ri := strings.IndexByte(r, sep)
			li := strings.IndexByte(l, sep)
			if ri > 0 && ri == li && r[:ri+1] == l[:li+1] && isLabelWord(r[:ri]) && len(r)-ri-1 >= 6 && len(l)-li-1 >= 6 {
				r, l = r[ri+1:], l[li+1:]
				changed = true
				strippedOne = true
				break
			}
		}
		if !strippedOne {
			break
		}
	}
	return r, l, changed
}

func hasAWSChunkedLiveHeader(hdr map[string][]string) bool {
	for k, vals := range hdr {
		if !strings.EqualFold(k, "Content-Encoding") {
			continue
		}
		for _, v := range vals {
			for _, part := range strings.Split(v, ",") {
				if strings.EqualFold(strings.TrimSpace(part), "aws-chunked") {
					return true
				}
			}
		}
	}
	return false
}

func unwrapAWSChunkedIfFramed(r *models.HTTPReq, input *req, recBytes, liveBytes []byte) ([]byte, []byte, bool) {
	recFramed := (r != nil && integrations.HasAWSChunkedEncoding(r.Header)) || bytes.Contains(recBytes, []byte(";chunk-signature="))
	liveFramed := (input != nil && hasAWSChunkedLiveHeader(input.header)) || bytes.Contains(liveBytes, []byte(";chunk-signature="))
	if !recFramed && !liveFramed {
		return recBytes, liveBytes, false
	}
	rOut, lOut := recBytes, liveBytes
	unwrapped := false
	if recFramed {
		if dec, ok := integrations.DecodeAWSChunked(recBytes); ok {
			rOut = dec
			unwrapped = true
		}
	}
	if liveFramed {
		if dec, ok := integrations.DecodeAWSChunked(liveBytes); ok {
			lOut = dec
			unwrapped = true
		}
	}
	return rOut, lOut, unwrapped
}

func (s *dynamicEvalState) evalRawBody(r *models.HTTPReq, input *req, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if r == nil {
		return s.markUnclear("body", "missing recorded HTTP request")
	}
	recBytes, recDecOK := decodedRecordedBody(r)
	if r.BodyUndecoded {
		if bytes.Equal(r.BodyRaw, input.body) {
			return true
		}
		enc := headerValue(r.Header, "Content-Encoding")
		if enc == "" || !pkg.IsSupportedContentEncoding(enc) {
			return s.markUnclear("body", "undecoded request body")
		}
		if !recDecOK {
			return s.refuse(refusePathShape, "body")
		}
	}
	liveBytes := input.body
	if bytes.Equal(recBytes, liveBytes) {
		return true
	}
	awsUnwrapped := false
	if rUn, lUn, unwrapped := unwrapAWSChunkedIfFramed(r, input, recBytes, liveBytes); unwrapped {
		if bytes.Equal(rUn, lUn) {
			s.addField("body", "aws-chunked")
			return true
		}
		recBytes, liveBytes = rUn, lUn
		awsUnwrapped = true
	}
	recCT := headerValue(r.Header, "Content-Type")
	liveCT := input.header.Get("Content-Type")
	mt := mediaTypeKey(recCT)
	if mt == "application/x-www-form-urlencoded" && !variables.IsJSONDoc(string(recBytes)) && !variables.IsJSONDoc(string(liveBytes)) {
		return s.evalFormBody("body", string(recBytes), string(liveBytes), k, opts, bindings)
	}
	if isMultipartMediaType(mt) {
		return s.evalMultipartBody("body", recCT, recBytes, liveCT, liveBytes, k, opts, bindings)
	}
	if strings.HasSuffix(mt, "ndjson") {
		return s.evalNDJSONBody("body", recBytes, liveBytes, k, opts, bindings)
	}
	if mt == "application/json" || strings.HasSuffix(mt, "+json") ||
		(variables.IsJSONDoc(string(recBytes)) && variables.IsJSONDoc(string(liveBytes))) {
		var (
			rv, lv   interface{}
			rok, lok bool
		)
		if !awsUnwrapped && !r.BodyUndecoded {
			rv, rok = recordedJSONDoc(r)
			lv, lok = input.decodedJSON()
		} else {
			rv, rok = decodeJSONDoc(recBytes)
			lv, lok = decodeJSONDoc(liveBytes)
		}
		if rok && lok {
			matchedAny := false
			if !s.evalJSONValues("body", "", false, rv, lv, k, opts, bindings, &matchedAny) {
				return false
			}
			if !matchedAny {
				s.addField("body", "reordered")
			}
			return true
		}
		if !rok && !lok {
			if isNDJSONLines(recBytes, liveBytes) {
				return s.evalNDJSONBody("body", recBytes, liveBytes, k, opts, bindings)
			}
			if hasTrailingOrNulJoinedJSON(recBytes) || hasTrailingOrNulJoinedJSON(liveBytes) {
				return s.refuse(refusePathShape, "body")
			}
			return s.markUnclear("body", "unparseable JSON request body")
		}
		return s.refuse(refusePathShape, "body")
	}
	if isXMLMediaType(mt) || (looksLikeXML(recBytes) && looksLikeXML(liveBytes)) {
		return s.evalXMLBody("body", recBytes, liveBytes, opts, bindings)
	}
	if len(recBytes) > maxDynamicBodyBytes || len(liveBytes) > maxDynamicBodyBytes {
		return s.evalPlainTextBody("body", recBytes, liveBytes, opts, bindings)
	}
	return s.evalBodyByMediaType("body", recCT, recBytes, liveCT, liveBytes, k, opts, bindings)
}

func isNDJSONMediaTypeOrLines(mt string, recBytes, liveBytes []byte) bool {
	if strings.HasSuffix(mt, "ndjson") {
		return true
	}
	if mt != "application/json" && !strings.HasSuffix(mt, "+json") {
		return false
	}
	if !bytes.ContainsRune(recBytes, '\n') || !bytes.ContainsRune(liveBytes, '\n') {
		return false
	}
	if _, rok := decodeJSONDoc(recBytes); rok {
		return false
	}
	if _, lok := decodeJSONDoc(liveBytes); lok {
		return false
	}
	return looksLikeNDJSON(recBytes) && looksLikeNDJSON(liveBytes)
}

func hasTrailingOrNulJoinedJSON(b []byte) bool {
	if bytes.IndexByte(b, 0) >= 0 {
		return true
	}
	t := bytes.TrimSpace(b)
	if len(t) == 0 || (t[0] != '{' && t[0] != '[') {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.UseNumber()
	var first any
	if err := dec.Decode(&first); err != nil {
		return false
	}
	_, err := dec.Token()
	return err != io.EOF
}

func isNDJSONLines(recBytes, liveBytes []byte) bool {
	if !bytes.ContainsRune(recBytes, '\n') || !bytes.ContainsRune(liveBytes, '\n') {
		return false
	}
	return looksLikeNDJSON(recBytes) && looksLikeNDJSON(liveBytes)
}

func looksLikeNDJSON(b []byte) bool {
	lines := bytes.Split(b, []byte{'\n'})
	count := 0
	for _, line := range lines {
		t := bytes.TrimSpace(line)
		if len(t) == 0 {
			continue
		}
		if _, ok := decodeJSONDoc(t); !ok {
			return false
		}
		count++
	}
	return count >= 2
}

func (s *dynamicEvalState) evalBodyByMediaType(
	prefix string,
	recCT string, recBytes []byte,
	liveCT string, liveBytes []byte,
	k *strictKnown,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	if bytes.Equal(recBytes, liveBytes) {
		return true
	}
	mt := mediaTypeKey(recCT)
	switch {
	case mt == "application/x-www-form-urlencoded" && !variables.IsJSONDoc(string(recBytes)) && !variables.IsJSONDoc(string(liveBytes)):
		return s.evalFormBody(prefix, string(recBytes), string(liveBytes), k, opts, bindings)
	case isMultipartMediaType(mt):
		return s.evalMultipartBody(prefix, recCT, recBytes, liveCT, liveBytes, k, opts, bindings)
	case mt == "application/http":
		return s.evalEmbeddedHTTPPart(prefix, recBytes, liveBytes, opts, bindings)
	case isNDJSONMediaTypeOrLines(mt, recBytes, liveBytes):
		return s.evalNDJSONBody(prefix, recBytes, liveBytes, k, opts, bindings)
	case mt == "application/json" || strings.HasSuffix(mt, "+json") || (variables.IsJSONDoc(string(recBytes)) && variables.IsJSONDoc(string(liveBytes))):
		return s.evalJSONBody(prefix, recBytes, liveBytes, k, opts, bindings)
	case isXMLMediaType(mt) || (looksLikeXML(recBytes) && looksLikeXML(liveBytes)):
		return s.evalXMLBody(prefix, recBytes, liveBytes, opts, bindings)
	case isBinaryBody(mt, recBytes) && isBinaryBody(mt, liveBytes):
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(prefix, "binary request body")
	case isBinaryBody(mt, recBytes) != isBinaryBody(mt, liveBytes):
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(prefix, "unknown request body framing")
	case isTextMediaType(mt) || (mt == "" && isUTF8Text(recBytes) && isUTF8Text(liveBytes)):
		return s.evalPlainTextBody(prefix, recBytes, liveBytes, opts, bindings)
	default:
		if rUn, lUn, unwrapped := unwrapAWSChunkedIfFramed(nil, nil, recBytes, liveBytes); unwrapped {
			if bytes.Equal(rUn, lUn) {
				s.addField(prefix, "aws-chunked")
				return true
			}
			recBytes, liveBytes = rUn, lUn
		}
		if isUTF8Text(recBytes) && isUTF8Text(liveBytes) {
			return s.evalPlainTextBody(prefix, recBytes, liveBytes, opts, bindings)
		}
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(prefix, "unknown request body framing")
	}
}

func isXMLMediaType(mt string) bool {
	return mt == "application/xml" || mt == "text/xml" || strings.HasSuffix(mt, "+xml")
}

func looksLikeXML(b []byte) bool {
	t := bytes.TrimSpace(b)
	return len(t) >= 3 && t[0] == '<' && t[len(t)-1] == '>'
}

func isTextMediaType(mt string) bool {
	return strings.HasPrefix(mt, "text/")
}

func (s *dynamicEvalState) evalEmbeddedHTTPPart(prefix string, recBytes, liveBytes []byte, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	rReq, rOK := parseInnerHTTPRequest(recBytes)
	lReq, lOK := parseInnerHTTPRequest(liveBytes)
	if !rOK || !lOK {
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(prefix, "unparseable embedded HTTP part")
	}
	if rReq.method != lReq.method {
		return s.refuse(refuseMethod, prefix+".method")
	}
	if rReq.url.Path != lReq.url.Path {
		if !s.evalPathSegmentsAt(s.ctx, prefix+".path", rReq.url.Path, lReq.url.Path, nil, opts, bindings) {
			return false
		}
	}
	rq, rqErr := url.ParseQuery(rReq.url.RawQuery)
	lq, lqErr := url.ParseQuery(lReq.url.RawQuery)
	if rqErr != nil || lqErr != nil {
		if !s.allowUnclear {
			return false
		}
		s.noteUnclear(prefix+".query", "unparseable embedded HTTP query")
		s.addField(prefix+".query", rReq.url.RawQuery)
	} else if !mapsEqualURLValues(rq, lq) {
		if !s.evalURLQueryMap(prefix+".query", rq, lq, opts, bindings) {
			return false
		}
	}
	// Enforce inner request-meaning headers just like strict_multipart.go.
	recSem := make(map[string]string)
	for hk, vs := range rReq.header {
		lk := strings.ToLower(hk)
		if innerSemanticHeader(lk) {
			recSem[lk] = strings.Join(vs, ",")
		}
	}
	liveSem := make(map[string][]string)
	for hk, vs := range lReq.header {
		lk := strings.ToLower(hk)
		if innerSemanticHeader(lk) {
			liveSem[lk] = append(liveSem[lk], vs...)
		}
	}
	semNames := make(map[string]bool, len(recSem)+len(liveSem))
	for name := range recSem {
		semNames[name] = true
	}
	for name := range liveSem {
		semNames[name] = true
	}
	for _, name := range sortedNames(semNames) {
		rv, inRec := recSem[name]
		lvs, inLive := liveSem[name]
		switch {
		case inRec && !inLive, !inRec && inLive:
			return s.refuse(refuseMeaningHeader, prefix+".header."+name)
		case !sameHeaderValue(name, rv, lvs):
			if name == "x-amz-copy-source" {
				if !s.evalCopySourceHeader(s.ctx, rv, strings.Join(lvs, ","), opts, bindings) {
					return false
				}
			} else {
				return s.refuse(refuseMeaningHeader, prefix+".header."+name)
			}
		}
	}
	recBody := bytes.TrimRight(rReq.body, "\r\n")
	liveBody := bytes.TrimRight(lReq.body, "\r\n")
	if !bytes.Equal(recBody, liveBody) {
		if !s.evalBodyByMediaType(prefix+".body", rReq.header.Get("Content-Type"), recBody, lReq.header.Get("Content-Type"), liveBody, nil, opts, bindings) {
			return false
		}
	}
	if len(s.fields) == 0 {
		s.addField(prefix, "http")
	}
	return true
}

func isUTF8Text(b []byte) bool {
	if len(b) == 0 || !utf8.Valid(b) {
		return false
	}
	for _, c := range b {
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' && c != '\f' && c != '\v' {
			return false
		}
	}
	return true
}

func (s *dynamicEvalState) evalFormValueSlice(path, key string, rvals, lvals []string, redacted map[string]bool, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	guarded := k != nil && k.guards(key)
	if sameMembers(rvals, lvals) || (k != nil && !guarded && (k.learnedAt(path, "") || redacted[key])) {
		return true
	}
	if k != nil && !guarded && len(rvals) == 1 && len(lvals) == 1 {
		if _, ok := envrewrite.MatchValue(k.envCtx, rvals[0], lvals[0]); ok {
			return true
		}
	}
	if k != nil {
		covered, refusal := k.fieldCovers(key, k.unredacted(rvals), lvals)
		if covered {
			return true
		}
		if refusal != nil {
			return s.refuse(refuseDynamicValDifferent, path)
		}
	}
	if len(rvals) != len(lvals) {
		return s.refuse(refuseItemCount, path)
	}
	for i := range rvals {
		if rvals[i] == lvals[i] {
			continue
		}
		if !s.evalValuePair(path, rvals[i], lvals[i], opts, bindings) {
			return false
		}
	}
	return true
}

func (s *dynamicEvalState) evalFormBody(prefix, recBody, liveBody string, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if s.ctx != nil && s.ctx.Err() != nil {
		return false
	}
	rf, rerr := url.ParseQuery(recBody)
	lf, lerr := url.ParseQuery(liveBody)
	if rerr != nil || lerr != nil {
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(prefix, "unparseable form request body")
	}
	var redacted map[string]bool
	if k != nil {
		redacted = k.redactedFormKeys(recBody)
	}
	if hasNumberedFormGroups(rf, lf) {
		probe := s.newBulkProbeState()
		inOrderOK := probe.evalFormBodyInOrderCore(prefix, rf, lf, redacted, k, opts, bindings)
		if s.ctx != nil && s.ctx.Err() != nil {
			return false
		}
		if inOrderOK {
			if len(probe.fields) > 0 || len(probe.pairs) > 0 {
				if rNon, lNon, exactOK := formNumberedGroupsExactEqualReordered(rf, lf); exactOK {
					nonProbe := s.newBulkProbeState()
					nonOK := (len(rNon) == 0 && len(lNon) == 0) ||
						nonProbe.evalFormBodyInOrderCore(prefix, rNon, lNon, redacted, k, opts, bindings)
					if s.ctx != nil && s.ctx.Err() != nil {
						return false
					}
					if nonOK && (!nonProbe.anyUnclear || probe.anyUnclear) {
						if len(rNon) > 0 || len(lNon) > 0 {
							if !s.evalFormBodyInOrderCore(prefix, rNon, lNon, redacted, k, opts, bindings) {
								return false
							}
						}
						s.bodyReordered = true
						if len(s.fields) == 0 {
							s.addField(prefix, "reordered")
						}
						return true
					}
				}
			}
			if !probe.anyUnclear {
				return s.evalFormBodyInOrder(prefix, rf, lf, redacted, k, opts, bindings)
			}
			reProbe := s.newBulkProbeState()
			if reProbe.evalFormBodyNumberedGroups(prefix, rf, lf, redacted, k, opts, bindings) && !reProbe.anyUnclear {
				return s.evalFormBodyNumberedGroups(prefix, rf, lf, redacted, k, opts, bindings)
			}
			if s.ctx != nil && s.ctx.Err() != nil {
				return false
			}
			return s.evalFormBodyInOrder(prefix, rf, lf, redacted, k, opts, bindings)
		}
		if !s.evalFormBodyNumberedGroups(prefix, rf, lf, redacted, k, opts, bindings) {
			if s.refusalReason == refuseNone {
				if probe.refusalReason != refuseNone {
					s.refusalReason = probe.refusalReason
					s.refusalPlace = probe.refusalPlace
				} else {
					s.refuse(refuseDynamicValDifferent, prefix)
				}
			}
			return false
		}
		return true
	}
	return s.evalFormBodyInOrder(prefix, rf, lf, redacted, k, opts, bindings)
}

func (s *dynamicEvalState) newBulkProbeState() *dynamicEvalState {
	return &dynamicEvalState{
		ctx:                s.ctx,
		allowUnclear:       s.allowUnclear,
		isWrite:            s.isWrite,
		isReadLookup:       s.isReadLookup,
		inPairProbe:        true,
		piiMaskSlotsLeft:   s.piiMaskSlotsLeft,
		inNestedText:       s.inNestedText,
		nestedJSONDepth:    s.nestedJSONDepth,
		liveMovedDate:      s.liveMovedDate,
		hasLiveMovedDate:   s.hasLiveMovedDate,
		listElemMovedDates: s.listElemMovedDates,
		marks:              s.marks,
		colMatch:           s.colMatch,
	}
}

func (s *dynamicEvalState) evalFormBodyInOrder(prefix string, rf, lf url.Values, redacted map[string]bool, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if !s.evalFormBodyInOrderCore(prefix, rf, lf, redacted, k, opts, bindings) {
		return false
	}
	if len(s.fields) == 0 {
		s.addField(prefix, "reordered")
	}
	return true
}

func (s *dynamicEvalState) evalFormBodyInOrderCore(prefix string, rf, lf url.Values, redacted map[string]bool, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	names := make(map[string]bool, len(rf)+len(lf))
	for key := range rf {
		names[key] = true
	}
	for key := range lf {
		names[key] = true
	}
	var handledPartDate map[string]bool
	if recPart, rKeys, rOK := extractPartitionedDateTuple(rf); rOK {
		if livePart, lKeys, lOK := extractPartitionedDateTuple(lf); lOK && sameStringBoolSet(rKeys, lKeys) && recPart != livePart {
			skipTuple := false
			for key := range rKeys {
				if (k != nil && k.n.body.Covers(key, "", false)) || redacted[key] {
					skipTuple = true
					break
				}
			}
			if !skipTuple {
				if !s.evalValuePair(prefix+".date", recPart, livePart, opts, bindings) {
					return false
				}
				handledPartDate = rKeys
			}
		}
	}
	var unmatchedRec, unmatchedLive []string
	for _, key := range sortedNames(names) {
		if handledPartDate[key] {
			continue
		}
		path := prefix + "." + key
		rvals, inRec := rf[key]
		lvals, inLive := lf[key]
		if k != nil && ((inRec && k.n.body.Covers(key, "", false)) || (!inRec && k.n.body.CoversAdded(key))) {
			continue
		}
		if !inLive {
			if k != nil && len(rvals) == 1 && !k.guards(key) {
				if _, ok := envrewrite.MatchEmptied(k.envCtx, rvals[0]); ok {
					continue
				}
			}
			unmatchedRec = append(unmatchedRec, key)
			continue
		}
		if !inRec {
			unmatchedLive = append(unmatchedLive, key)
			continue
		}
		if !s.evalFormValueSlice(path, key, rvals, lvals, redacted, k, opts, bindings) {
			return false
		}
	}
	if len(unmatchedRec) != len(unmatchedLive) {
		return s.refuse(refuseMissingOrExtraKey, prefix)
	}
	if len(unmatchedRec) == 1 {
		rk, lk := unmatchedRec[0], unmatchedLive[0]
		if !s.evalDynamicSegment(prefix+".<key>", rk, lk, opts, bindings) {
			return false
		}
		if !s.evalFormValueSlice(prefix+"."+rk, rk, rf[rk], lf[lk], redacted, k, opts, bindings) {
			return false
		}
	} else if len(unmatchedRec) >= 2 {
		bothPlain := stringSliceHasPlainWord(unmatchedRec) && stringSliceHasPlainWord(unmatchedLive)
		canceled := func() bool { return s.ctx != nil && s.ctx.Err() != nil }
		matchedEdges, status := matchBipartiteOutcomes(len(unmatchedRec), len(unmatchedLive), func(ri, lj int) dynMatchOutcome {
			rk, lk := unmatchedRec[ri], unmatchedLive[lj]
			crossPair := isPlainWordForListPairing(rk) != isPlainWordForListPairing(lk)
			if bothPlain && crossPair {
				return dynMatchOutcome{}
			}
			probe := &dynamicEvalState{
				ctx:             s.ctx,
				allowUnclear:    s.allowUnclear,
				inPairProbe:     true,
				inNestedText:    s.inNestedText,
				nestedJSONDepth: s.nestedJSONDepth,
			}
			if !probe.evalDynamicSegment(prefix+".<key>", rk, lk, opts, bindings) {
				return dynMatchOutcome{}
			}
			if !probe.evalFormValueSlice(prefix+"."+rk, rk, rf[rk], lf[lk], redacted, k, opts, bindings) {
				return dynMatchOutcome{}
			}
			return dynMatchOutcome{
				matched:            true,
				liveIdx:            lj,
				rememberedHits:     probe.boundHits,
				anyUnclear:         probe.anyUnclear,
				plainWordCrossPair: crossPair,
				dynDiffs:           len(probe.fields),
			}
		}, canceled)
		if status == bipartiteBudget {
			if !s.allowUnclear {
				return false
			}
			return s.markUnclear(prefix, "form key comparison budget reached")
		}
		if status != bipartiteMatched {
			return s.refuse(refuseDynamicValDifferent, prefix)
		}
		for ri, rk := range unmatchedRec {
			lk := unmatchedLive[matchedEdges[ri].liveIdx]
			if !s.evalDynamicSegment(prefix+".<key>", rk, lk, opts, bindings) {
				return false
			}
			if !s.evalFormValueSlice(prefix+"."+rk, rk, rf[rk], lf[lk], redacted, k, opts, bindings) {
				return false
			}
		}
	}
	return true
}

const maxBulkReorderUnmatched = 64

type numberedFormItem struct {
	slot    int
	slotKey string
	fields  map[string][]string
	rawKeys map[string]string
}

// parseNumberedFormKey splits a numbered form batch key such as
// "PublishBatchRequestEntries.member.1.Message",
// "SendMessageBatchRequestEntry.2.MessageBody", "Tag.1.Key", "Items.1", or
// "line_items[0][price]" into (groupPrefix, slotNum, slotKey, suffix, ok).
// The returned groupPrefix is tagged with its delimiter style ("\x00." vs
// "\x00[") so dot- and bracket-delimited keys never collide in the same group.
func parseNumberedFormKey(key string) (groupPrefix string, slotNum int, slotKey string, suffix string, ok bool) {
	// 1) Dot-delimited numbered segment: <prefix>.<digits>[.<suffix>]
	parts := strings.Split(key, ".")
	if len(parts) >= 2 {
		for i := 1; i < len(parts); i++ {
			seg := parts[i]
			if len(seg) == 0 || len(seg) > 6 || !isAllDigits(seg) {
				continue
			}
			n, err := strconv.Atoi(seg)
			if err != nil {
				continue
			}
			grp := strings.Join(parts[:i], ".")
			if grp == "" {
				continue
			}
			suf := ""
			if i+1 < len(parts) {
				suf = strings.Join(parts[i+1:], ".")
			}
			return grp + "\x00.", n, seg, suf, true
		}
	}
	// 2) Bracket-delimited numbered segment: <prefix>[<digits>]<suffix>,
	// scanning across nested brackets such as order[line_items][0][price].
	for pos := 0; pos < len(key); {
		relLB := strings.IndexByte(key[pos:], '[')
		if relLB < 0 {
			break
		}
		lb := pos + relLB
		relRB := strings.IndexByte(key[lb+1:], ']')
		if relRB < 0 {
			break
		}
		rb := lb + 1 + relRB
		seg := key[lb+1 : rb]
		if lb > 0 && len(seg) > 0 && len(seg) <= 6 && isAllDigits(seg) {
			if n, err := strconv.Atoi(seg); err == nil {
				return key[:lb] + "\x00[", n, seg, key[rb+1:], true
			}
		}
		pos = rb + 1
	}
	return "", 0, "", "", false
}

func numberedGroupDisplayName(grp string) string {
	if idx := strings.IndexByte(grp, 0); idx >= 0 {
		return grp[:idx]
	}
	return grp
}

func collectNumberedFormGroups(form url.Values) (nonNumbered url.Values, groups map[string][]numberedFormItem, ok bool) {
	type groupBuild struct {
		bySlot map[string]*numberedFormItem
	}
	builds := make(map[string]*groupBuild)
	keyParsed := make(map[string]struct {
		grp     string
		slotNum int
		slotKey string
		suf     string
	})
	for key := range form {
		if grp, slotNum, slotKey, suf, parsed := parseNumberedFormKey(key); parsed {
			gb := builds[grp]
			if gb == nil {
				gb = &groupBuild{bySlot: make(map[string]*numberedFormItem)}
				builds[grp] = gb
			}
			item := gb.bySlot[slotKey]
			if item == nil {
				item = &numberedFormItem{
					slot:    slotNum,
					slotKey: slotKey,
					fields:  make(map[string][]string),
					rawKeys: make(map[string]string),
				}
				gb.bySlot[slotKey] = item
			}
			if _, dup := item.fields[suf]; dup {
				return nil, nil, false
			}
			item.fields[suf] = form[key]
			item.rawKeys[suf] = key
			keyParsed[key] = struct {
				grp     string
				slotNum int
				slotKey string
				suf     string
			}{grp, slotNum, slotKey, suf}
		}
	}
	nonNumbered = make(url.Values)
	groups = make(map[string][]numberedFormItem)
	for grp, gb := range builds {
		if len(gb.bySlot) < 2 {
			continue
		}
		items := make([]numberedFormItem, 0, len(gb.bySlot))
		for _, it := range gb.bySlot {
			items = append(items, *it)
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].slot != items[j].slot {
				return items[i].slot < items[j].slot
			}
			return items[i].slotKey < items[j].slotKey
		})
		groups[grp] = items
	}
	for key, vals := range form {
		if p, parsed := keyParsed[key]; parsed {
			if _, isGrp := groups[p.grp]; isGrp {
				continue
			}
		}
		nonNumbered[key] = vals
	}
	return nonNumbered, groups, true
}

func hasNumberedFormGroups(rf, lf url.Values) bool {
	_, rg, rOK := collectNumberedFormGroups(rf)
	if !rOK || len(rg) == 0 {
		return false
	}
	_, lg, lOK := collectNumberedFormGroups(lf)
	return lOK && len(lg) > 0
}

func formNumberedGroupsExactEqualReordered(rf, lf url.Values) (url.Values, url.Values, bool) {
	rNon, rGroups, rOK := collectNumberedFormGroups(rf)
	lNon, lGroups, lOK := collectNumberedFormGroups(lf)
	if !rOK || !lOK || len(rGroups) == 0 || len(rGroups) != len(lGroups) {
		return nil, nil, false
	}
	reordered := false
	for grp, rItems := range rGroups {
		lItems, exists := lGroups[grp]
		if !exists || len(rItems) != len(lItems) {
			return nil, nil, false
		}
		counts := make(map[string]int, len(lItems))
		for i, it := range lItems {
			key := numberedFormItemExactKey(it)
			counts[key]++
			if !reordered && (rItems[i].slotKey != it.slotKey || numberedFormItemExactKey(rItems[i]) != key) {
				reordered = true
			}
		}
		for _, it := range rItems {
			key := numberedFormItemExactKey(it)
			if counts[key] == 0 {
				return nil, nil, false
			}
			counts[key]--
		}
	}
	if !reordered {
		return nil, nil, false
	}
	return rNon, lNon, true
}

func numberedFormItemExactKey(it numberedFormItem) string {
	sufs := make([]string, 0, len(it.fields))
	for suf := range it.fields {
		sufs = append(sufs, suf)
	}
	sort.Strings(sufs)
	var b strings.Builder
	for _, suf := range sufs {
		vals := append([]string(nil), it.fields[suf]...)
		sort.Strings(vals)
		b.WriteString(strconv.Itoa(len(suf)))
		b.WriteByte(':')
		b.WriteString(suf)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(len(vals)))
		b.WriteByte('[')
		for _, v := range vals {
			b.WriteString(strconv.Itoa(len(v)))
			b.WriteByte(':')
			b.WriteString(v)
			b.WriteByte(',')
		}
		b.WriteString("];")
	}
	return b.String()
}

func (s *dynamicEvalState) evalNumberedFormItemPair(
	prefix string,
	rItem, lItem numberedFormItem,
	rf, lf url.Values,
	redacted map[string]bool,
	k *strictKnown,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	sufs := make(map[string]bool, len(rItem.fields)+len(lItem.fields))
	for suf := range rItem.fields {
		sufs[suf] = true
	}
	for suf := range lItem.fields {
		sufs[suf] = true
	}
	for _, suf := range sortedNames(sufs) {
		rvals, inRec := rItem.fields[suf]
		lvals, inLive := lItem.fields[suf]
		rk := rItem.rawKeys[suf]
		lk := lItem.rawKeys[suf]
		keyForCheck := rk
		if keyForCheck == "" {
			keyForCheck = lk
		}
		if k != nil && ((inRec && k.n.body.Covers(rk, "", false)) || (!inRec && k.n.body.CoversAdded(lk))) {
			continue
		}
		if !inLive {
			if k != nil && len(rvals) == 1 && !k.guards(rk) {
				if _, ok := envrewrite.MatchEmptied(k.envCtx, rvals[0]); ok {
					continue
				}
			}
			return s.refuse(refuseMissingOrExtraKey, prefix+"."+keyForCheck)
		}
		if !inRec {
			return s.refuse(refuseMissingOrExtraKey, prefix+"."+keyForCheck)
		}
		path := prefix + "." + rk
		if !s.evalFormValueSlice(path, rk, rvals, lvals, redacted, k, opts, bindings) {
			return false
		}
	}
	return true
}

func (s *dynamicEvalState) evalFormBodyNumberedGroups(
	prefix string,
	rf, lf url.Values,
	redacted map[string]bool,
	k *strictKnown,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	if s.ctx != nil && s.ctx.Err() != nil {
		return false
	}
	rNon, rGroups, rOK := collectNumberedFormGroups(rf)
	lNon, lGroups, lOK := collectNumberedFormGroups(lf)
	if !rOK || !lOK || len(rGroups) == 0 || len(rGroups) != len(lGroups) {
		return false
	}
	grpNames := make([]string, 0, len(rGroups))
	for grp := range rGroups {
		grpNames = append(grpNames, grp)
	}
	sort.Strings(grpNames)
	for _, grp := range grpNames {
		if _, ok := lGroups[grp]; !ok {
			return s.refuse(refuseMissingOrExtraKey, prefix+"."+numberedGroupDisplayName(grp))
		}
	}
	if len(rNon) > 0 || len(lNon) > 0 {
		if !s.evalFormBodyInOrderCore(prefix, rNon, lNon, redacted, k, opts, bindings) {
			return false
		}
	}

	for _, grp := range grpNames {
		if s.ctx != nil && s.ctx.Err() != nil {
			return false
		}
		dispGrp := numberedGroupDisplayName(grp)
		rItems := rGroups[grp]
		lItems := lGroups[grp]
		if len(rItems) != len(lItems) {
			return s.refuse(refuseItemCount, prefix+"."+dispGrp)
		}
		// Cancel exact-equal items 1-to-1 first.
		liveByKey := make(map[string][]int, len(lItems))
		for li, it := range lItems {
			key := numberedFormItemExactKey(it)
			liveByKey[key] = append(liveByKey[key], li)
		}
		matchedLive := make([]bool, len(lItems))
		var unRec []int
		for ri, it := range rItems {
			key := numberedFormItemExactKey(it)
			if idxs := liveByKey[key]; len(idxs) > 0 {
				matchedLive[idxs[0]] = true
				liveByKey[key] = idxs[1:]
				continue
			}
			unRec = append(unRec, ri)
		}
		var unLive []int
		for li := range lItems {
			if !matchedLive[li] {
				unLive = append(unLive, li)
			}
		}
		if len(unRec) == 0 && len(unLive) == 0 {
			continue
		}
		if len(unRec) != len(unLive) {
			return s.refuse(refuseItemCount, prefix+"."+dispGrp)
		}
		if len(unRec) > maxBulkReorderUnmatched {
			// Take out same-position items that already fit first (so a batch
			// with >64 items carrying fresh IDs plus 1 changed business value
			// drops the fitting positions and refuses the changed item).
			unLiveSet := make(map[int]bool, len(unLive))
			for _, li := range unLive {
				unLiveSet[li] = true
			}
			var remRec []int
			matchedPos := make(map[int]bool)
			for _, ri := range unRec {
				if s.ctx != nil && s.ctx.Err() != nil {
					return false
				}
				if !unLiveSet[ri] {
					remRec = append(remRec, ri)
					continue
				}
				probe := s.newBulkProbeState()
				if probe.evalNumberedFormItemPair(prefix, rItems[ri], lItems[ri], rf, lf, redacted, k, opts, bindings) {
					if !s.evalNumberedFormItemPair(prefix, rItems[ri], lItems[ri], rf, lf, redacted, k, opts, bindings) {
						return false
					}
					matchedPos[ri] = true
					continue
				}
				remRec = append(remRec, ri)
			}
			if len(matchedPos) > 0 {
				var remLive []int
				for _, li := range unLive {
					if !matchedPos[li] {
						remLive = append(remLive, li)
					}
				}
				unRec, unLive = remRec, remLive
				if len(unRec) == 0 && len(unLive) == 0 {
					continue
				}
			}
		}
		if len(unRec) > maxBulkReorderUnmatched {
			if !s.allowUnclear {
				return false
			}
			s.bodyReordered = true
			if !s.markUnclear(prefix+"."+dispGrp, "form batch comparison budget reached") {
				return false
			}
			continue
		}
		if len(unRec) == 1 {
			if !s.evalNumberedFormItemPair(prefix, rItems[unRec[0]], lItems[unLive[0]], rf, lf, redacted, k, opts, bindings) {
				return false
			}
			continue
		}
		canceled := func() bool { return s.ctx != nil && s.ctx.Err() != nil }
		matchedEdges, status := matchBipartiteOutcomes(len(unRec), len(unLive), func(ri, lj int) dynMatchOutcome {
			probe := s.newBulkProbeState()
			if !probe.evalNumberedFormItemPair(prefix, rItems[unRec[ri]], lItems[unLive[lj]], rf, lf, redacted, k, opts, bindings) {
				return dynMatchOutcome{}
			}
			return dynMatchOutcome{
				matched:        true,
				liveIdx:        lj,
				rememberedHits: probe.boundHits,
				anyUnclear:     probe.anyUnclear,
				dynDiffs:       len(probe.fields),
			}
		}, canceled)
		if s.ctx != nil && s.ctx.Err() != nil {
			return false
		}
		if status == bipartiteBudget {
			if !s.allowUnclear {
				return false
			}
			s.bodyReordered = true
			if !s.markUnclear(prefix+"."+dispGrp, "form batch comparison budget reached") {
				return false
			}
			continue
		}
		if status != bipartiteMatched {
			return s.refuse(refuseDynamicValDifferent, prefix+"."+dispGrp)
		}
		for ri, rIdx := range unRec {
			lIdx := unLive[matchedEdges[ri].liveIdx]
			if !s.evalNumberedFormItemPair(prefix, rItems[rIdx], lItems[lIdx], rf, lf, redacted, k, opts, bindings) {
				return false
			}
		}
	}
	s.bodyReordered = true
	if len(s.fields) == 0 {
		s.addField(prefix, "reordered")
	}
	return true
}

func (s *dynamicEvalState) evalNDJSONLine(linePrefix string, rLine, lLine []byte, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot, matchedAny *bool) bool {
	if bytes.Equal(rLine, lLine) {
		return true
	}
	rv, rok := decodeJSONDoc(rLine)
	lv, lok := decodeJSONDoc(lLine)
	if !rok && !lok {
		if !s.evalPlainTextBody(linePrefix, rLine, lLine, opts, bindings) {
			return false
		}
		*matchedAny = true
		return true
	}
	if rok != lok {
		return s.refuse(refusePathShape, linePrefix)
	}
	lineMatched := false
	if !s.evalJSONValues(linePrefix, "", false, rv, lv, k, opts, bindings, &lineMatched) {
		return false
	}
	if lineMatched {
		*matchedAny = true
	}
	return true
}

func isBulkActionHeaderLine(line []byte) (takesDoc bool, ok bool) {
	v, decOK := decodeJSONDoc(line)
	if !decOK {
		return false, false
	}
	m, isMap := v.(map[string]interface{})
	if !isMap || len(m) != 1 {
		return false, false
	}
	for k, val := range m {
		if _, valIsMap := val.(map[string]interface{}); !valIsMap {
			return false, false
		}
		switch k {
		case "index", "create", "update":
			return true, true
		case "delete":
			return false, true
		default:
			return false, false
		}
	}
	return false, false
}

// groupNDJSONItems partitions NDJSON lines into logical items. When every line
// follows Elasticsearch/OpenSearch _bulk framing (index/create/update action
// line paired with its document line, or standalone delete action line), each
// operation stays atomic; otherwise each line is a single item.
func groupNDJSONItems(lines [][]byte) (items [][][]byte, isBulk bool) {
	var bulkItems [][][]byte
	validBulk := len(lines) > 0
	for i := 0; i < len(lines); {
		takesDoc, ok := isBulkActionHeaderLine(lines[i])
		if !ok {
			validBulk = false
			break
		}
		if takesDoc {
			if i+1 >= len(lines) {
				validBulk = false
				break
			}
			bulkItems = append(bulkItems, [][]byte{lines[i], lines[i+1]})
			i += 2
		} else {
			bulkItems = append(bulkItems, [][]byte{lines[i]})
			i++
		}
	}
	if validBulk {
		return bulkItems, true
	}
	single := make([][][]byte, len(lines))
	for i, line := range lines {
		single[i] = [][]byte{line}
	}
	return single, false
}

func ndjsonItemExactKey(item [][]byte) string {
	var b strings.Builder
	for i, line := range item {
		if i > 0 {
			b.WriteByte('\n')
		}
		if v, ok := decodeJSONDoc(line); ok {
			if canon, err := json.Marshal(v); err == nil {
				b.Write(canon)
				continue
			}
		}
		b.Write(line)
	}
	return b.String()
}

func (s *dynamicEvalState) evalNDJSONItemPair(prefix string, itemIdx int, rItem, lItem [][]byte, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot, matchedAny *bool) bool {
	if len(rItem) != len(lItem) {
		return s.refuse(refusePathShape, prefix+"["+strconv.Itoa(itemIdx)+"]")
	}
	for sub := range rItem {
		linePrefix := prefix + "[" + strconv.Itoa(itemIdx) + "]"
		if len(rItem) > 1 {
			linePrefix += "." + strconv.Itoa(sub)
		}
		if !s.evalNDJSONLine(linePrefix, rItem[sub], lItem[sub], k, opts, bindings, matchedAny) {
			return false
		}
	}
	return true
}

func ndjsonExactEqualReordered(rLines, lLines [][]byte) bool {
	rItems, rBulk := groupNDJSONItems(rLines)
	lItems, lBulk := groupNDJSONItems(lLines)
	if rBulk != lBulk || len(rItems) != len(lItems) {
		return false
	}
	counts := make(map[string]int, len(lItems))
	for _, item := range lItems {
		counts[ndjsonItemExactKey(item)]++
	}
	for _, item := range rItems {
		key := ndjsonItemExactKey(item)
		if counts[key] == 0 {
			return false
		}
		counts[key]--
	}
	return true
}

func (s *dynamicEvalState) evalNDJSONBody(prefix string, recBytes, liveBytes []byte, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if s.ctx != nil && s.ctx.Err() != nil {
		return false
	}
	splitNonEmpty := func(b []byte) [][]byte {
		raw := bytes.Split(b, []byte{'\n'})
		out := make([][]byte, 0, len(raw))
		for _, line := range raw {
			t := bytes.TrimSpace(line)
			if len(t) > 0 {
				out = append(out, t)
			}
		}
		return out
	}
	rLines := splitNonEmpty(recBytes)
	lLines := splitNonEmpty(liveBytes)
	if len(rLines) == 0 && len(lLines) == 0 {
		return s.markUnclear(prefix, "empty NDJSON body")
	}
	if len(rLines) != len(lLines) {
		return s.refuse(refuseItemCount, prefix)
	}
	// Fast in-order pass first.
	evalInOrder := func(target *dynamicEvalState) (bool, bool) {
		matchedAny := false
		for i := range rLines {
			linePrefix := prefix + "[" + strconv.Itoa(i) + "]"
			if !target.evalNDJSONLine(linePrefix, rLines[i], lLines[i], k, opts, bindings, &matchedAny) {
				return false, matchedAny
			}
		}
		return true, matchedAny
	}
	if len(rLines) == 1 {
		ok, matchedAny := evalInOrder(s)
		if !ok {
			return false
		}
		if !matchedAny && len(s.fields) == 0 {
			s.addField(prefix, "reordered")
		}
		return true
	}
	probe := s.newBulkProbeState()
	inOrderOK, _ := evalInOrder(probe)
	if s.ctx != nil && s.ctx.Err() != nil {
		return false
	}
	if inOrderOK {
		if (len(probe.fields) > 0 || len(probe.pairs) > 0) && ndjsonExactEqualReordered(rLines, lLines) {
			s.bodyReordered = true
			if len(s.fields) == 0 {
				s.addField(prefix, "reordered")
			}
			return true
		}
		if !probe.anyUnclear {
			ok, matchedAny := evalInOrder(s)
			if !ok {
				return false
			}
			if !matchedAny && len(s.fields) == 0 {
				s.addField(prefix, "reordered")
			}
			return true
		}
		reProbe := s.newBulkProbeState()
		if reProbe.evalNDJSONBodyReordered(prefix, rLines, lLines, k, opts, bindings) && !reProbe.anyUnclear {
			return s.evalNDJSONBodyReordered(prefix, rLines, lLines, k, opts, bindings)
		}
		if s.ctx != nil && s.ctx.Err() != nil {
			return false
		}
		ok, matchedAny := evalInOrder(s)
		if !ok {
			return false
		}
		if !matchedAny && len(s.fields) == 0 {
			s.addField(prefix, "reordered")
		}
		return true
	}
	if !s.evalNDJSONBodyReordered(prefix, rLines, lLines, k, opts, bindings) {
		if s.refusalReason == refuseNone {
			if probe.refusalReason != refuseNone {
				s.refusalReason = probe.refusalReason
				s.refusalPlace = probe.refusalPlace
			} else {
				s.refuse(refuseDynamicValDifferent, prefix)
			}
		}
		return false
	}
	return true
}

func (s *dynamicEvalState) evalNDJSONBodyReordered(prefix string, rLines, lLines [][]byte, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if s.ctx != nil && s.ctx.Err() != nil {
		return false
	}
	// Reordered bulk fallback: group ES/OpenSearch _bulk action+doc pairs
	// (or single lines for plain NDJSON), cancel exact-equal items first,
	// and bipartite-match up to 64 remaining unmatched items.
	rItems, rBulk := groupNDJSONItems(rLines)
	lItems, lBulk := groupNDJSONItems(lLines)
	if rBulk != lBulk || len(rItems) != len(lItems) {
		return s.refuse(refusePathShape, prefix)
	}
	liveByKey := make(map[string][]int, len(lItems))
	for li, item := range lItems {
		key := ndjsonItemExactKey(item)
		liveByKey[key] = append(liveByKey[key], li)
	}
	matchedLive := make([]bool, len(lItems))
	var unRec []int
	for ri, item := range rItems {
		key := ndjsonItemExactKey(item)
		if idxs := liveByKey[key]; len(idxs) > 0 {
			matchedLive[idxs[0]] = true
			liveByKey[key] = idxs[1:]
			continue
		}
		unRec = append(unRec, ri)
	}
	var unLive []int
	for li := range lItems {
		if !matchedLive[li] {
			unLive = append(unLive, li)
		}
	}
	if len(unRec) == 0 && len(unLive) == 0 {
		s.bodyReordered = true
		if len(s.fields) == 0 {
			s.addField(prefix, "reordered")
		}
		return true
	}
	if len(unRec) != len(unLive) {
		return s.refuse(refuseItemCount, prefix)
	}
	if len(unRec) > maxBulkReorderUnmatched {
		// Take out same-position items that already fit first (so a bulk body
		// with >64 in-order items carrying fresh IDs plus 1 changed business
		// value drops the fitting positions and refuses the changed item).
		unLiveSet := make(map[int]bool, len(unLive))
		for _, li := range unLive {
			unLiveSet[li] = true
		}
		var remRec []int
		matchedPos := make(map[int]bool)
		for _, ri := range unRec {
			if s.ctx != nil && s.ctx.Err() != nil {
				return false
			}
			if !unLiveSet[ri] {
				remRec = append(remRec, ri)
				continue
			}
			p := s.newBulkProbeState()
			pMatched := false
			if p.evalNDJSONItemPair(prefix, ri, rItems[ri], lItems[ri], k, opts, bindings, &pMatched) {
				posMatched := false
				if !s.evalNDJSONItemPair(prefix, ri, rItems[ri], lItems[ri], k, opts, bindings, &posMatched) {
					return false
				}
				matchedPos[ri] = true
				continue
			}
			remRec = append(remRec, ri)
		}
		if len(matchedPos) > 0 {
			var remLive []int
			for _, li := range unLive {
				if !matchedPos[li] {
					remLive = append(remLive, li)
				}
			}
			unRec, unLive = remRec, remLive
			if len(unRec) == 0 && len(unLive) == 0 {
				s.bodyReordered = true
				if len(s.fields) == 0 {
					s.addField(prefix, "reordered")
				}
				return true
			}
		}
	}
	if len(unRec) > maxBulkReorderUnmatched {
		if !s.allowUnclear {
			return false
		}
		s.bodyReordered = true
		return s.markUnclear(prefix, "bulk comparison budget reached")
	}
	matchedAny := false
	if len(unRec) == 1 {
		if !s.evalNDJSONItemPair(prefix, unRec[0], rItems[unRec[0]], lItems[unLive[0]], k, opts, bindings, &matchedAny) {
			return false
		}
		s.bodyReordered = true
		if len(s.fields) == 0 {
			s.addField(prefix, "reordered")
		}
		return true
	}
	canceled := func() bool { return s.ctx != nil && s.ctx.Err() != nil }
	matchedEdges, status := matchBipartiteOutcomes(len(unRec), len(unLive), func(ri, lj int) dynMatchOutcome {
		rIdx, lIdx := unRec[ri], unLive[lj]
		if len(rItems[rIdx]) != len(lItems[lIdx]) {
			return dynMatchOutcome{}
		}
		p := s.newBulkProbeState()
		pMatched := false
		if !p.evalNDJSONItemPair(prefix, rIdx, rItems[rIdx], lItems[lIdx], k, opts, bindings, &pMatched) {
			return dynMatchOutcome{}
		}
		return dynMatchOutcome{
			matched:        true,
			liveIdx:        lj,
			rememberedHits: p.boundHits,
			anyUnclear:     p.anyUnclear,
			dynDiffs:       len(p.fields),
		}
	}, canceled)
	if s.ctx != nil && s.ctx.Err() != nil {
		return false
	}
	if status == bipartiteBudget {
		if !s.allowUnclear {
			return false
		}
		s.bodyReordered = true
		return s.markUnclear(prefix, "bulk comparison budget reached")
	}
	if status != bipartiteMatched {
		return s.refuse(refuseDynamicValDifferent, prefix)
	}
	for ri, rIdx := range unRec {
		lIdx := unLive[matchedEdges[ri].liveIdx]
		if !s.evalNDJSONItemPair(prefix, rIdx, rItems[rIdx], lItems[lIdx], k, opts, bindings, &matchedAny) {
			return false
		}
	}
	s.bodyReordered = true
	if len(s.fields) == 0 {
		s.addField(prefix, "reordered")
	}
	return true
}

func (s *dynamicEvalState) evalJSONBody(prefix string, recBytes, liveBytes []byte, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	rv, rok := decodeJSONDoc(recBytes)
	lv, lok := decodeJSONDoc(liveBytes)
	if !rok && !lok {
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(prefix, "unparseable JSON body")
	}
	if rok != lok {
		return s.refuse(refusePathShape, prefix)
	}
	risk := ""
	if prefix != "body" && strings.HasPrefix(prefix, "body.") {
		risk = strings.TrimPrefix(prefix, "body.")
	}
	matchedAny := false
	if !s.evalJSONValues(prefix, risk, false, rv, lv, k, opts, bindings, &matchedAny) {
		return false
	}
	if !matchedAny {
		s.addField(prefix, "reordered")
	}
	return true
}

func (s *dynamicEvalState) evalJSONValues(exact, risk string, learned bool, r, l interface{}, k *strictKnown, opts dynamicval.Options, bindings dynamicBindingSnapshot, matchedAny *bool) bool {
	name := "body"
	guarded, liveOK := false, false
	if k != nil && risk != "" {
		name = "body." + risk
		recOK := k.n.body.Covers(risk, scalarText(r), isScalar(r))
		liveOK = k.n.body.Covers(risk, scalarText(l), isScalar(l))
		if recOK && liveOK {
			return true
		}
		recHeld := !isScalar(r) || !k.redacted(scalarText(r))
		if refusal := k.bodyRefusal(risk, outside(!liveOK, valueShape(l, true)), outside(!recOK && recHeld, valueShape(r, true))); refusal != nil {
			guarded = true
		}
	}
	if k != nil && isScalar(r) && k.redacted(scalarText(r)) && (!guarded || liveOK) {
		return true
	}
	if k != nil {
		learned = !guarded && !k.noiseBarred(exact) && (learned || k.learnedAt(exact, name))
	}
	if jsonKind(r) != jsonKind(l) {
		if k != nil && !guarded && !k.noiseBarred(exact) && l == nil {
			if rs, okR := r.(string); okR {
				if _, ok := envrewrite.MatchEmptied(k.envCtx, rs); ok {
					return true
				}
			}
		}
		return s.refuse(refusePathShape, exact)
	}
	switch rv := r.(type) {
	case map[string]interface{}:
		lv, ok := l.(map[string]interface{})
		if !ok {
			return s.refuse(refusePathShape, exact)
		}
		_, recRPC := rv["jsonrpc"]
		_, liveRPC := lv["jsonrpc"]
		isJSONRPC := recRPC && liveRPC
		keys := make(map[string]bool, len(rv)+len(lv))
		for key := range rv {
			keys[key] = true
		}
		for key := range lv {
			keys[key] = true
		}
		var unmatchedRec, unmatchedLive []string
		for _, key := range sortedNames(keys) {
			childRisk := key
			if risk != "" {
				childRisk = risk + "." + key
			}
			rc, inRec := rv[key]
			lc, inLive := lv[key]
			switch {
			case inRec && inLive:
				childOpts := opts
				childOpts.JSONRPCRootID = exact == "body" && isJSONRPC && key == "id"
				if !s.evalJSONValues(exact+"."+key, childRisk, learned, rc, lc, k, childOpts, bindings, matchedAny) {
					return false
				}
			case k != nil && inRec && (k.n.body.Covers(childRisk, scalarText(rc), false) || (isScalar(rc) && k.redacted(scalarText(rc)) && !k.guards(childRisk))),
				k != nil && !inRec && k.n.body.CoversAdded(childRisk):
				continue
			case inRec && !inLive:
				if k != nil && !k.guards(childRisk) {
					if rs, okR := rc.(string); okR {
						if _, ok := envrewrite.MatchEmptied(k.envCtx, rs); ok {
							continue
						}
					}
				}
				if s.marks.allowsDiff(exact+"."+key, "", "") {
					s.noteMarkedNoiseExcuse(exact + "." + key)
					*matchedAny = true
					continue
				}
				unmatchedRec = append(unmatchedRec, key)
			case !inRec && inLive:
				if s.marks.allowsDiff(exact+"."+key, "", "") {
					s.noteMarkedNoiseExcuse(exact + "." + key)
					*matchedAny = true
					continue
				}
				unmatchedLive = append(unmatchedLive, key)
			default:
				return s.refuse(refuseMissingOrExtraKey, exact+"."+key)
			}
		}
		if len(unmatchedRec) == 0 && len(unmatchedLive) == 0 {
			return true
		}
		if len(unmatchedRec) != len(unmatchedLive) {
			return s.refuse(refuseMissingOrExtraKey, exact)
		}
		if len(unmatchedRec) == 1 {
			rk, lk := unmatchedRec[0], unmatchedLive[0]
			childRisk := rk
			if risk != "" {
				childRisk = risk + "." + rk
			}
			if !s.evalDynamicSegment(exact+".<key>", rk, lk, opts, bindings) {
				return false
			}
			*matchedAny = true
			return s.evalJSONValues(exact+"."+rk, childRisk, learned, rv[rk], lv[lk], k, opts, bindings, matchedAny)
		}
		bothPlainKeys := stringSliceHasPlainWord(unmatchedRec) && stringSliceHasPlainWord(unmatchedLive)
		canceled := func() bool { return s.ctx != nil && s.ctx.Err() != nil }
		matchedEdges, status := matchBipartiteOutcomes(len(unmatchedRec), len(unmatchedLive), func(ri, lj int) dynMatchOutcome {
			rk, lk := unmatchedRec[ri], unmatchedLive[lj]
			crossPair := isPlainWordForListPairing(rk) != isPlainWordForListPairing(lk)
			if bothPlainKeys && crossPair {
				return dynMatchOutcome{}
			}
			childRisk := rk
			if risk != "" {
				childRisk = risk + "." + rk
			}
			probe := &dynamicEvalState{
				ctx:             s.ctx,
				allowUnclear:    s.allowUnclear,
				inPairProbe:     true,
				inNestedText:    s.inNestedText,
				nestedJSONDepth: s.nestedJSONDepth,
			}
			if !probe.evalDynamicSegment(exact+".<key>", rk, lk, opts, bindings) {
				return dynMatchOutcome{}
			}
			probeMatched := false
			if !probe.evalJSONValues(exact+"."+rk, childRisk, learned, rv[rk], lv[lk], k, opts, bindings, &probeMatched) {
				return dynMatchOutcome{}
			}
			return dynMatchOutcome{
				matched:            true,
				liveIdx:            lj,
				rememberedHits:     probe.boundHits,
				anyUnclear:         probe.anyUnclear,
				plainWordCrossPair: crossPair,
				dynDiffs:           len(probe.fields),
			}
		}, canceled)
		if status == bipartiteBudget {
			if !s.allowUnclear {
				return false
			}
			*matchedAny = true
			return s.markUnclear(exact, "object key comparison budget reached")
		}
		if status != bipartiteMatched {
			return s.refuse(refuseDynamicValDifferent, exact)
		}
		for ri, rk := range unmatchedRec {
			lk := unmatchedLive[matchedEdges[ri].liveIdx]
			childRisk := rk
			if risk != "" {
				childRisk = risk + "." + rk
			}
			if !s.evalDynamicSegment(exact+".<key>", rk, lk, opts, bindings) {
				return false
			}
			*matchedAny = true
			if !s.evalJSONValues(exact+"."+rk, childRisk, learned, rv[rk], lv[lk], k, opts, bindings, matchedAny) {
				return false
			}
		}
		return true
	case []interface{}:
		lv, ok := l.([]interface{})
		if !ok {
			return s.refuse(refusePathShape, exact)
		}
		// Jackson Java LocalDate ([YYYY,M,D]) and LocalDateTime
		// ([YYYY,M,D,h,m], [YYYY,M,D,h,m,s], [YYYY,M,D,h,m,s,nanos]) serialize
		// as integer arrays and may omit trailing :00 seconds or 0 nanos.
		if rISO, rKind, okR := formatJavaDateArray(rv); okR {
			if lISO, lKind, okL := formatJavaDateArray(lv); okL && rKind == lKind {
				if rISO == lISO {
					return true
				}
				if !s.evalValuePair(exact, rISO, lISO, opts, bindings) {
					return false
				}
				*matchedAny = true
				return true
			}
		}
		if len(rv) != len(lv) {
			return s.refuse(refuseItemCount, exact)
		}
		elemRisk := risk + "[]"
		snapFields := len(s.fields)
		snapRecVals := len(s.recVals)
		snapLiveVals := len(s.liveVals)
		snapTimePairs := len(s.timePairs)
		snapPairs := len(s.pairs)
		snapBound := s.boundHits
		snapAnyLiveBound := s.anyLiveBound
		snapUnclear := s.anyUnclear
		snapUnclearCount := s.unclearCount
		snapEarlierAnswerUnclear := s.anyEarlierAnswerUnclear
		snapUnclearNonIndexIncomp := s.unclearNonIndexIncomp
		snapUnclearMayBeAppMade := s.unclearMayBeAppMade
		snapUnclearNonMeasured := s.unclearNonMeasured
		snapUnclearInURL := s.unclearInURL
		snapUnclearInPath := s.unclearInPath
		snapUnclearInQuery := s.unclearInQuery
		snapHasTimeDiff := s.hasTimeDiff
		snapHasNonTimeDiff := s.hasNonTimeDiff
		snapHasNonExactTZ := s.hasNonExactTZTimeDiff
		snapClockMismatch := s.hasClockMismatch
		snapNonDateOrTime := s.hasNonDateOrTimeDiff
		snapMarkedExcuse := s.hasMarkedNoiseExcuse
		snapHasDatedShortNum := s.hasDatedShortNum
		snapDatedShortNumDist := s.datedShortNumDist
		snapOverlapText := s.hasOverlapText
		snapUnclearField := s.unclearField
		snapUnclearReason := s.unclearReason
		snapRefusalReason := s.refusalReason
		snapRefusalPlace := s.refusalPlace
		snapMatched := *matchedAny

		inOrderBothPlain := len(rv) >= 2 && anySliceDiffHasPlainWord(rv, lv)
		inOrderOK := true
		for i := range rv {
			elemExact := exact + "[" + strconv.Itoa(i) + "]"
			if inOrderBothPlain {
				if rs, okR := rv[i].(string); okR {
					if ls, okL := lv[i].(string); okL && rs != ls && isPlainWordForListPairing(rs) != isPlainWordForListPairing(ls) {
						excused := k != nil && (k.redacted(rs) || k.learnedAt(elemExact, "body."+elemRisk))
						if !excused && k != nil {
							_, excused = envrewrite.MatchValue(k.envCtx, rs, ls)
						}
						if !excused {
							inOrderOK = false
							break
						}
					}
				}
			}
			if !s.evalJSONValues(elemExact, elemRisk, learned, rv[i], lv[i], k, opts, bindings, matchedAny) {
				inOrderOK = false
				break
			}
		}
		if inOrderOK {
			return true
		}
		inOrderRefusalReason := s.refusalReason
		inOrderRefusalPlace := s.refusalPlace
		// Roll back partial in-order state before trying bounded unordered match.
		s.fields = s.fields[:snapFields]
		s.recVals = s.recVals[:snapRecVals]
		s.liveVals = s.liveVals[:snapLiveVals]
		s.timePairs = s.timePairs[:snapTimePairs]
		if len(s.pairs) > snapPairs {
			s.pairs = s.pairs[:snapPairs]
			if s.seenPair != nil {
				clear(s.seenPair)
				for _, p := range s.pairs {
					s.seenPair[p.recorded+"\x00"+p.live] = true
				}
			}
		}
		s.boundHits = snapBound
		s.anyLiveBound = snapAnyLiveBound
		s.anyUnclear = snapUnclear
		s.unclearCount = snapUnclearCount
		s.anyEarlierAnswerUnclear = snapEarlierAnswerUnclear
		s.unclearNonIndexIncomp = snapUnclearNonIndexIncomp
		s.unclearMayBeAppMade = snapUnclearMayBeAppMade
		s.unclearNonMeasured = snapUnclearNonMeasured
		s.unclearInURL = snapUnclearInURL
		s.unclearInPath = snapUnclearInPath
		s.unclearInQuery = snapUnclearInQuery
		s.hasTimeDiff = snapHasTimeDiff
		s.hasNonTimeDiff = snapHasNonTimeDiff
		s.hasNonExactTZTimeDiff = snapHasNonExactTZ
		s.hasClockMismatch = snapClockMismatch
		s.hasNonDateOrTimeDiff = snapNonDateOrTime
		s.hasMarkedNoiseExcuse = snapMarkedExcuse
		s.hasDatedShortNum = snapHasDatedShortNum
		s.datedShortNumDist = snapDatedShortNumDist
		s.hasOverlapText = snapOverlapText
		s.unclearField = snapUnclearField
		s.unclearReason = snapUnclearReason
		s.refusalReason = snapRefusalReason
		s.refusalPlace = snapRefusalPlace
		*matchedAny = snapMatched

		n := len(rv)
		if n < 2 || opts.MockReplay {
			if inOrderRefusalReason != refuseNone {
				return s.refuse(inOrderRefusalReason, inOrderRefusalPlace)
			}
			return s.refuse(refuseDynamicValDifferent, exact)
		}
		liveBuckets := make(map[string][]int, n)
		canonOK := true
		for j := 0; j < n; j++ {
			kb, err := json.Marshal(lv[j])
			if err != nil {
				canonOK = false
				break
			}
			ks := string(kb)
			liveBuckets[ks] = append(liveBuckets[ks], j)
		}
		var unRec, unLive []int
		if canonOK {
			liveUsed := make([]bool, n)
			unRec = make([]int, 0, n)
			for i := 0; i < n; i++ {
				kb, err := json.Marshal(rv[i])
				if err != nil {
					canonOK = false
					break
				}
				ks := string(kb)
				if q := liveBuckets[ks]; len(q) > 0 {
					liveUsed[q[0]] = true
					liveBuckets[ks] = q[1:]
				} else {
					unRec = append(unRec, i)
				}
			}
			if canonOK {
				unLive = make([]int, 0, len(unRec))
				for j := 0; j < n; j++ {
					if !liveUsed[j] {
						unLive = append(unLive, j)
					}
				}
			}
		}
		if !canonOK {
			unRec = make([]int, n)
			unLive = make([]int, n)
			for i := 0; i < n; i++ {
				unRec[i] = i
				unLive[i] = i
			}
		}
		if len(unRec) == 0 {
			return true
		}
		if len(unRec) != len(unLive) {
			return s.refuse(refuseItemCount, exact)
		}
		if len(unRec) == 1 {
			return s.evalJSONValues(exact+"["+strconv.Itoa(unRec[0])+"]", elemRisk, learned, rv[unRec[0]], lv[unLive[0]], k, opts, bindings, matchedAny)
		}
		// When n*n exceeds the quadratic bipartite pair budget, first compare
		// position i with i to the end so positional matches are committed and
		// only the remaining differing indices are paired (refusing a changed
		// business field whenever at most 64 positions differ).
		if len(unRec)*len(unLive) > maxBipartitePairChecks && len(unRec) == len(unLive) {
			remRec := make([]int, 0, len(unRec))
			remLive := make([]int, 0, len(unLive))
			for idx := range unRec {
				if idx&63 == 0 && s.ctx != nil && s.ctx.Err() != nil {
					return false
				}
				ri, li := unRec[idx], unLive[idx]
				probe := &dynamicEvalState{
					ctx:             s.ctx,
					allowUnclear:    s.allowUnclear,
					inPairProbe:     true,
					inNestedText:    s.inNestedText,
					nestedJSONDepth: s.nestedJSONDepth,
				}
				probeMatched := false
				if probe.evalJSONValues(exact+"["+strconv.Itoa(ri)+"]", elemRisk, learned, rv[ri], lv[li], k, opts, bindings, &probeMatched) {
					_ = s.evalJSONValues(exact+"["+strconv.Itoa(ri)+"]", elemRisk, learned, rv[ri], lv[li], k, opts, bindings, matchedAny)
					continue
				}
				remRec = append(remRec, ri)
				remLive = append(remLive, li)
			}
			unRec, unLive = remRec, remLive
			if len(unRec) == 0 {
				return true
			}
			if len(unRec) == 1 {
				return s.evalJSONValues(exact+"["+strconv.Itoa(unRec[0])+"]", elemRisk, learned, rv[unRec[0]], lv[unLive[0]], k, opts, bindings, matchedAny)
			}
		}
		if len(unRec)*len(unLive) > maxBipartitePairChecks {
			if remRec, remLive, okAnchor := s.partitionJSONObjectsByAnchorKey(exact, elemRisk, learned, rv, lv, unRec, unLive, k, opts, bindings, matchedAny); !okAnchor {
				return false
			} else {
				unRec, unLive = remRec, remLive
				if len(unRec) == 0 {
					return true
				}
				if len(unRec) != len(unLive) {
					return s.refuse(refuseItemCount, exact)
				}
				if len(unRec) == 1 {
					return s.evalJSONValues(exact+"["+strconv.Itoa(unRec[0])+"]", elemRisk, learned, rv[unRec[0]], lv[unLive[0]], k, opts, bindings, matchedAny)
				}
			}
		}
		bothPlainArr := indexedAnySliceHasPlainWord(rv, unRec) && indexedAnySliceHasPlainWord(lv, unLive)
		canceled := func() bool { return s.ctx != nil && s.ctx.Err() != nil }
		matchedEdges, status := matchBipartiteOutcomes(len(unRec), len(unLive), func(ri, lj int) dynMatchOutcome {
			rIdx, lIdx := unRec[ri], unLive[lj]
			crossPair := false
			if rs, okR := rv[rIdx].(string); okR {
				if ls, okL := lv[lIdx].(string); okL && rs != ls {
					crossPair = isPlainWordForListPairing(rs) != isPlainWordForListPairing(ls)
					if bothPlainArr && crossPair {
						return dynMatchOutcome{}
					}
				}
			}
			probe := &dynamicEvalState{
				ctx:             s.ctx,
				allowUnclear:    s.allowUnclear,
				inPairProbe:     true,
				inNestedText:    s.inNestedText,
				nestedJSONDepth: s.nestedJSONDepth,
			}
			probeMatched := false
			if !probe.evalJSONValues(exact+"["+strconv.Itoa(rIdx)+"]", elemRisk, learned, rv[rIdx], lv[lIdx], k, opts, bindings, &probeMatched) {
				return dynMatchOutcome{}
			}
			return dynMatchOutcome{
				matched:            true,
				liveIdx:            lj,
				rememberedHits:     probe.boundHits,
				anyUnclear:         probe.anyUnclear,
				plainWordCrossPair: crossPair,
				dynDiffs:           len(probe.fields),
			}
		}, canceled)
		if status == bipartiteBudget {
			if !s.allowUnclear {
				return false
			}
			*matchedAny = true
			return s.markUnclear(exact, "array comparison budget reached")
		}
		if status != bipartiteMatched {
			if inOrderRefusalReason != refuseNone {
				return s.refuse(inOrderRefusalReason, inOrderRefusalPlace)
			}
			return s.refuse(refuseDynamicValDifferent, exact)
		}
		for ri, rIdx := range unRec {
			lIdx := unLive[matchedEdges[ri].liveIdx]
			if !s.evalJSONValues(exact+"["+strconv.Itoa(rIdx)+"]", elemRisk, learned, rv[rIdx], lv[lIdx], k, opts, bindings, matchedAny) {
				return false
			}
		}
		return true
	default:
		if !isScalar(r) || !isScalar(l) {
			return s.refuse(refusePathShape, exact)
		}
		if sameScalar(r, l) || learned {
			return true
		}
		if k != nil && !guarded && !k.noiseBarred(exact) {
			if rs, okR := r.(string); okR {
				if ls, okL := l.(string); okL {
					if _, ok := envrewrite.MatchValue(k.envCtx, rs, ls); ok {
						return true
					}
				}
			}
		}
		if guarded {
			return s.refuse(refuseDynamicValDifferent, exact)
		}
		rsText, lsText := scalarText(r), scalarText(l)
		if !s.evalValuePair(exact, rsText, lsText, opts, bindings) {
			return false
		}
		*matchedAny = true
		return true
	}
}

// bodiesAreJSONRPCObjects reports whether both recorded and live request
// bodies decode as top-level JSON objects containing a "jsonrpc" key, reusing
// cached decoded JSON documents so repeated candidates avoid re-decoding.
func bodiesAreJSONRPCObjects(rec *models.HTTPReq, input *req) bool {
	if rec == nil || input == nil {
		return false
	}
	if !strings.Contains(rec.Body, "\"jsonrpc\"") || !bytes.Contains(input.body, []byte("\"jsonrpc\"")) {
		return false
	}
	rv, rok := recordedJSONDoc(rec)
	if !rok {
		return false
	}
	rm, ok := rv.(map[string]interface{})
	if !ok {
		return false
	}
	if _, has := rm["jsonrpc"]; !has {
		return false
	}
	lv, lok := input.decodedJSON()
	if !lok {
		return false
	}
	lm, ok := lv.(map[string]interface{})
	if !ok {
		return false
	}
	_, has := lm["jsonrpc"]
	return has
}

// partitionJSONObjectsByAnchorKey pairs JSON object array elements in O(n) by
// an exact-matching static scalar anchor key (for example "amount" or "sku")
// when n*n exceeds maxBipartitePairChecks. Only unique 1-to-1 exact-key buckets
// are committed directly; any remaining unmatched elements are returned for
// standard comparison (which immediately proves single-element business diffs).
func (s *dynamicEvalState) partitionJSONObjectsByAnchorKey(
	exact, elemRisk string,
	learned bool,
	rv, lv []interface{},
	unRec, unLive []int,
	k *strictKnown,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
	matchedAny *bool,
) ([]int, []int, bool) {
	if len(unRec) != len(unLive) || len(unRec) < 2 {
		return unRec, unLive, true
	}
	firstMap, ok := rv[unRec[0]].(map[string]interface{})
	if !ok || len(firstMap) == 0 {
		return unRec, unLive, true
	}
	for _, ri := range unRec {
		if _, ok := rv[ri].(map[string]interface{}); !ok {
			return unRec, unLive, true
		}
	}
	for _, li := range unLive {
		if _, ok := lv[li].(map[string]interface{}); !ok {
			return unRec, unLive, true
		}
	}

	// Candidate anchor keys: scalar keys present on the first object, sorted
	// deterministically, skipping keys covered by noise/learned/redaction.
	candKeys := make([]string, 0, len(firstMap))
	for fk, fv := range firstMap {
		if !isScalar(fv) || isTimestampLikeString(scalarText(fv)) {
			continue
		}
		if k != nil {
			childRisk := elemRisk + "." + fk
			if k.n.body.Covers(childRisk, scalarText(fv), true) || k.learnedAt(exact+"[0]."+fk, "body."+childRisk) {
				continue
			}
		}
		candKeys = append(candKeys, fk)
	}
	sort.Strings(candKeys)

	bestKey := ""
	bestUniqueMatches := 0
	for _, fk := range candKeys {
		recBuckets := make(map[string]int, len(unRec))
		liveBuckets := make(map[string]int, len(unLive))
		allPresent := true
		for _, ri := range unRec {
			val, exists := rv[ri].(map[string]interface{})[fk]
			if !exists || !isScalar(val) {
				allPresent = false
				break
			}
			recBuckets[scalarText(val)]++
		}
		if !allPresent {
			continue
		}
		for _, li := range unLive {
			val, exists := lv[li].(map[string]interface{})[fk]
			if !exists || !isScalar(val) {
				allPresent = false
				break
			}
			liveBuckets[scalarText(val)]++
		}
		if !allPresent {
			continue
		}
		uniqueMatches := 0
		for valStr, rCnt := range recBuckets {
			if rCnt == 1 && liveBuckets[valStr] == 1 {
				uniqueMatches++
			}
		}
		if uniqueMatches > bestUniqueMatches {
			bestUniqueMatches = uniqueMatches
			bestKey = fk
		}
	}

	// Require at least half of elements to pair uniquely on the anchor key so
	// we only partition on genuinely identifying static keys (never on an
	// incidental boolean/enum key with huge buckets).
	if bestKey == "" || bestUniqueMatches*2 < len(unRec) {
		return unRec, unLive, true
	}

	recByVal := make(map[string][]int, len(unRec))
	for _, ri := range unRec {
		keyVal := scalarText(rv[ri].(map[string]interface{})[bestKey])
		recByVal[keyVal] = append(recByVal[keyVal], ri)
	}
	liveByVal := make(map[string][]int, len(unLive))
	for _, li := range unLive {
		keyVal := scalarText(lv[li].(map[string]interface{})[bestKey])
		liveByVal[keyVal] = append(liveByVal[keyVal], li)
	}

	remRec := make([]int, 0, len(unRec)-bestUniqueMatches)
	usedLive := make(map[int]bool, bestUniqueMatches)
	for _, ri := range unRec {
		keyVal := scalarText(rv[ri].(map[string]interface{})[bestKey])
		if len(recByVal[keyVal]) == 1 && len(liveByVal[keyVal]) == 1 {
			li := liveByVal[keyVal][0]
			if !s.evalJSONValues(exact+"["+strconv.Itoa(ri)+"]", elemRisk, learned, rv[ri], lv[li], k, opts, bindings, matchedAny) {
				return nil, nil, false
			}
			usedLive[li] = true
			continue
		}
		remRec = append(remRec, ri)
	}
	remLive := make([]int, 0, len(remRec))
	for _, li := range unLive {
		if !usedLive[li] {
			remLive = append(remLive, li)
		}
	}
	return remRec, remLive, true
}

func (s *dynamicEvalState) evalXMLBody(prefix string, recBytes, liveBytes []byte, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	rDec := xml.NewDecoder(bytes.NewReader(recBytes))
	lDec := xml.NewDecoder(bytes.NewReader(liveBytes))
	passCharset := func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	rDec.CharsetReader = passCharset
	lDec.CharsetReader = passCharset
	rDec.Entity = xml.HTMLEntity
	lDec.Entity = xml.HTMLEntity
	var stack []string
	matchedAny := false

	nextTok := func(dec *xml.Decoder) (xml.Token, error) {
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.Comment, xml.ProcInst, xml.Directive:
				continue
			case xml.CharData:
				if len(bytes.TrimSpace(t)) == 0 {
					continue
				}
				return xml.CopyToken(t), nil
			default:
				return xml.CopyToken(t), nil
			}
		}
	}

	for {
		rt, rerr := nextTok(rDec)
		lt, lerr := nextTok(lDec)
		if rerr == io.EOF && lerr == io.EOF {
			if !matchedAny {
				s.addField(prefix, "reordered")
			}
			return true
		}
		if (rerr == io.EOF) != (lerr == io.EOF) && (rerr == nil || lerr == nil) {
			return s.refuse(refuseItemCount, prefix)
		}
		if rerr != nil || lerr != nil {
			// Unparseable XML (for example XML 1.1 or an undeclared entity)
			// is judged as text via dynamicval: Unclear is served, one notice.
			return s.evalPlainTextBody(prefix, recBytes, liveBytes, opts, bindings)
		}
		switch rTok := rt.(type) {
		case xml.StartElement:
			lTok, ok := lt.(xml.StartElement)
			if !ok || rTok.Name != lTok.Name {
				return s.refuse(refusePathShape, prefix)
			}
			if len(rTok.Attr) != len(lTok.Attr) {
				return s.refuse(refuseMissingOrExtraKey, prefix+"."+rTok.Name.Local)
			}
			stack = append(stack, rTok.Name.Local)
			rAttrs := make(map[xml.Name]string, len(rTok.Attr))
			for _, a := range rTok.Attr {
				rAttrs[a.Name] = a.Value
			}
			if len(rAttrs) != len(rTok.Attr) {
				return s.refuse(refuseMissingOrExtraKey, prefix+"."+rTok.Name.Local)
			}
			for _, la := range lTok.Attr {
				rv, exists := rAttrs[la.Name]
				if !exists {
					return s.refuse(refuseMissingOrExtraKey, prefix+"."+strings.Join(stack, ".")+"@"+la.Name.Local)
				}
				if rv == la.Value {
					continue
				}
				attrPath := prefix + "." + strings.Join(stack, ".") + "@" + la.Name.Local
				if !s.evalValuePair(attrPath, rv, la.Value, opts, bindings) {
					return false
				}
				matchedAny = true
			}
		case xml.EndElement:
			lTok, ok := lt.(xml.EndElement)
			if !ok || rTok.Name != lTok.Name || len(stack) == 0 {
				return s.refuse(refusePathShape, prefix)
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			lTok, ok := lt.(xml.CharData)
			if !ok {
				return s.refuse(refusePathShape, prefix)
			}
			rText := strings.TrimSpace(string(rTok))
			lText := strings.TrimSpace(string(lTok))
			if rText == lText {
				continue
			}
			elemPath := prefix
			if len(stack) > 0 {
				elemPath = prefix + "." + strings.Join(stack, ".")
			}
			if !s.evalValuePair(elemPath, rText, lText, opts, bindings) {
				return false
			}
			matchedAny = true
		default:
			return s.markUnclear(prefix, "unhandled XML token")
		}
	}
}

type parsedMultipartPart struct {
	name      string
	filename  string
	ct        string
	headers   map[string]string
	body      []byte
	oversized bool
	bodyLen   int64
	bodyHash  [32]byte
}

func parseMultipartPartsForDynamic(ct string, body []byte) ([]parsedMultipartPart, bool) {
	_, params, err := mime.ParseMediaType(ct)
	if err != nil || params["boundary"] == "" {
		return nil, false
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var parts []parsedMultipartPart
	for idx := 0; ; idx++ {
		p, err := mr.NextPart()
		if err == io.EOF {
			return parts, len(parts) > 0
		}
		if err != nil {
			return nil, false
		}
		data, rerr := io.ReadAll(io.LimitReader(p, maxDynamicBodyBytes+1))
		oversized := false
		var bodyLen int64
		var bodyHash [32]byte
		if rerr == nil && len(data) > maxDynamicBodyBytes {
			oversized = true
			h := sha256.New()
			_, _ = h.Write(data)
			nMore, cerr := io.Copy(h, p)
			rerr = cerr
			bodyLen = int64(len(data)) + nMore
			h.Sum(bodyHash[:0])
			data = nil
		}
		_ = p.Close()
		if rerr != nil {
			return nil, false
		}
		// Keep only normalized Content-Type on multipart parts (matching
		// strict_multipart.go): part Content-Length, Content-MD5, Digest,
		// Content-Transfer-Encoding, Content-Disposition, and Content-ID vary
		// across runs for generated attachments and must never refuse.
		hdrs := make(map[string]string, 1)
		if ctVal := p.Header.Get("Content-Type"); ctVal != "" {
			hdrs["content-type"] = mediaTypeKey(ctVal)
		}
		name := p.FormName()
		if name == "" {
			name = "part" + strconv.Itoa(idx)
		}
		parts = append(parts, parsedMultipartPart{
			name:      name,
			filename:  p.FileName(),
			ct:        p.Header.Get("Content-Type"),
			headers:   hdrs,
			body:      data,
			oversized: oversized,
			bodyLen:   bodyLen,
			bodyHash:  bodyHash,
		})
	}
}

func (s *dynamicEvalState) evalMultipartBody(
	prefix string,
	recCT string, recBytes []byte,
	liveCT string, liveBytes []byte,
	k *strictKnown,
	opts dynamicval.Options,
	bindings dynamicBindingSnapshot,
) bool {
	rParts, rok := parseMultipartPartsForDynamic(recCT, recBytes)
	lParts, lok := parseMultipartPartsForDynamic(liveCT, liveBytes)
	if !rok || !lok {
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(prefix, "unparseable multipart body")
	}
	if len(rParts) != len(lParts) {
		return s.refuse(refuseItemCount, prefix)
	}
	if strings.EqualFold(mediaTypeKey(recCT), "multipart/form-data") && strings.EqualFold(mediaTypeKey(liveCT), "multipart/form-data") {
		sort.SliceStable(rParts, func(i, j int) bool { return rParts[i].name < rParts[j].name })
		sort.SliceStable(lParts, func(i, j int) bool { return lParts[i].name < lParts[j].name })
	}
	for i := range rParts {
		rp, lp := rParts[i], lParts[i]
		if rp.name != lp.name {
			return s.refuse(refuseMissingOrExtraKey, prefix+"."+rp.name)
		}
		if !maps.Equal(rp.headers, lp.headers) {
			return s.refuse(refusePathShape, prefix+"."+rp.name)
		}
		partPath := prefix + "." + rp.name
		if rp.filename != lp.filename {
			if !s.evalDynamicSegment(partPath+".filename", rp.filename, lp.filename, opts, bindings) {
				return false
			}
		}
		if rp.oversized || lp.oversized {
			if rp.oversized && lp.oversized && rp.bodyLen == lp.bodyLen && rp.bodyHash == lp.bodyHash {
				continue
			}
			s.noteUnclear(partPath, "multipart part exceeds dynamic comparison size limit")
			s.addField(partPath, "oversized_part")
			continue
		}
		if bytes.Equal(rp.body, lp.body) {
			continue
		}
		if k != nil && rp.filename == "" {
			if k.n.body.Covers(rp.name, "", false) || (!k.guards(rp.name) && (k.learnedAt(partPath, "") || k.redacted(string(rp.body)))) {
				continue
			}
		}
		if !s.evalBodyByMediaType(partPath, rp.ct, rp.body, lp.ct, lp.body, k, opts, bindings) {
			return false
		}
	}
	if len(s.fields) == 0 {
		s.addField(prefix, "multipart")
	}
	return true
}

// outsideGapPlainTextWriteBodyChanged reports whether an outside-of-test write
// after a test (gap or post-last-test shutdown, never app startup before the
// first test) carries a plain-text body whose differing or added words fail
// the shared dynamicval token judge. In release mode (KEPLOY_PROVEN unset)
// this matches the released version by refusing changed shutdown/gap plain-text publishes
// (502, reported in outside_test_misses) while keeping startup publishes
// answered.
func outsideGapPlainTextWriteBodyChanged(ctx context.Context, mockDb integrations.MockMemDb, input *req, m *models.Mock) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || isReadOnlyOrLookupHTTPInput(input) {
		return false
	}
	if !isOutsideCallInGap(mockDb) || isHTTPBeforeFirstTest(mockDb) {
		return false
	}
	if len(input.body) == 0 {
		return false
	}
	recBody := m.Spec.HTTPReq.EffectiveBody()
	if recBody == "" {
		return false
	}
	recTrim := strings.TrimSpace(recBody)
	liveTrim := strings.TrimSpace(string(input.body))
	if recTrim == "" || liveTrim == "" || recTrim == liveTrim {
		return false
	}
	recCT := mediaTypeKey(headerValue(m.Spec.HTTPReq.Header, "Content-Type"))
	liveCT := mediaTypeKey(input.header.Get("Content-Type"))
	if strings.Contains(recCT, "json") || strings.Contains(liveCT, "json") ||
		isXMLMediaType(recCT) || isXMLMediaType(liveCT) ||
		recCT == "application/x-www-form-urlencoded" || liveCT == "application/x-www-form-urlencoded" ||
		isMultipartMediaType(recCT) || isMultipartMediaType(liveCT) {
		return false
	}
	if recTrim[0] == '{' || recTrim[0] == '[' || recTrim[0] == '<' ||
		liveTrim[0] == '{' || liveTrim[0] == '[' || liveTrim[0] == '<' {
		return false
	}
	if strings.Contains(recTrim, "=") && strings.Contains(liveTrim, "=") &&
		!strings.ContainsAny(recTrim, " \t\r\n") && !strings.ContainsAny(liveTrim, " \t\r\n") {
		return false
	}
	if !isUTF8Text([]byte(recTrim)) || !isUTF8Text([]byte(liveTrim)) {
		return false
	}
	opts := dynamicval.Options{
		FieldName:  "body",
		RecordedAt: recordedTimestampOf(m),
		Now:        integrations.AppClockNow(mockDb, time.Now()),
		AppZone:    httpAppZoneOf(ctx),
	}
	st := dynamicEvalState{
		ctx:          ctx,
		mock:         m,
		allowUnclear: true,
		isWrite:      true,
		recMock:      m,
	}
	if v, _, _ := dynamicval.MatchFieldValueVerdict("body", recTrim, liveTrim, opts); v == dynamicval.VerdictAppMinted {
		return false
	}
	return !st.evalPlainTextTokens("body", recTrim, liveTrim, opts, dynamicBindingSnapshot{})
}

func isPlainTextShortNumber(tok string) bool {
	if len(tok) == 0 || len(tok) > 4 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return false
		}
	}
	return true
}

// evalPlainTextTokens judges a differing plain-text body or line token by
// token against the shared dynamicval judge. Differing or added words (such as
// "after 1" -> "after 1-changed") are refused; only tokens whose format proves
// self-change (UUID, hash, date, time, measured value, <=4-digit number, or
// URL whose differing parts pass evalURLValue) are excused.
func (s *dynamicEvalState) evalPlainTextTokens(prefix, recText, liveText string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	rToks := strings.Fields(recText)
	lToks := strings.Fields(liveText)
	if len(rToks) == 0 || len(rToks) != len(lToks) {
		return s.refuse(refuseDynamicValDifferent, prefix)
	}
	matchedAny := false
	for i := range rToks {
		if rToks[i] == lToks[i] {
			continue
		}
		matchedAny = true
		rt, lt := trimMatchingPunctuation(rToks[i], lToks[i])
		if rt == "" || lt == "" {
			return s.refuse(refuseDynamicValDifferent, prefix)
		}
		if ri, li := strings.IndexByte(rt, '='), strings.IndexByte(lt, '='); ri > 0 && ri == li &&
			rt[:ri+1] == lt[:li+1] && isLabelWord(rt[:ri]) {
			rt, lt = rt[ri+1:], lt[li+1:]
		}
		if rt == "" || lt == "" {
			return s.refuse(refuseDynamicValDifferent, prefix)
		}
		if rt == lt {
			continue
		}
		if (strings.HasPrefix(rt, "http://") || strings.HasPrefix(rt, "https://")) &&
			(strings.HasPrefix(lt, "http://") || strings.HasPrefix(lt, "https://")) {
			if !s.evalURLValue(prefix+".url", rt, lt, opts, bindings) {
				return false
			}
			continue
		}
		if isPlainTextShortNumber(rt) && isPlainTextShortNumber(lt) {
			s.addField(prefix, rt)
			continue
		}
		if s.allowUnclear && len(rToks) >= 3 &&
			isAllASCIIDigits(rt) && isAllASCIIDigits(lt) &&
			len(rt) >= 5 && len(rt) <= 8 && len(lt) >= 5 && len(lt) <= 8 {
			if httpUnclearValueRefusedByRule5(s.ctx, s.recMock, prefix, rt, lt, "plain text numeric code", dynamicval.KindNone) {
				s.rule5Refused = true
				return s.refuse(refuseDynamicValDifferent, prefix)
			}
			s.noteUnclear(prefix, "plain text numeric code")
			s.addField(prefix, rt)
			continue
		}
		v, kind, reason := dynamicval.MatchFieldValueVerdict(prefix, rt, lt, opts)
		if v == dynamicval.VerdictUnclear && kind != dynamicval.KindMeasured && opts.IndexIncomplete {
			completeOpts := opts
			completeOpts.IndexIncomplete = false
			if v2, k2, r2 := dynamicval.MatchFieldValueVerdict(prefix, rt, lt, completeOpts); v2 == dynamicval.VerdictAppMinted || (v2 == dynamicval.VerdictUnclear && k2 == dynamicval.KindMeasured) {
				v, kind, reason = v2, k2, r2
			}
		}
		switch {
		case v == dynamicval.VerdictDifferent:
			return s.refuse(refuseDynamicValDifferent, prefix)
		case v == dynamicval.VerdictAppMinted || (v == dynamicval.VerdictUnclear && kind == dynamicval.KindMeasured):
			if v == dynamicval.VerdictAppMinted && shouldEchoDynamicKind(prefix, kind) {
				s.addPair(rt, lt)
			}
			if kind == dynamicval.KindTimestamp {
				s.addTimeField(prefix, rt, lt, true)
			} else {
				s.addField(prefix, rt)
			}
			continue
		case v == dynamicval.VerdictUnclear && s.allowUnclear && isAllASCIIDigits(rt) && isAllASCIIDigits(lt):
			if httpUnclearValueRefusedByRule5(s.ctx, s.recMock, prefix, rt, lt, reason, kind) {
				s.rule5Refused = true
				return s.refuse(refuseDynamicValDifferent, prefix)
			}
			s.noteUnclear(prefix, reason)
			s.addField(prefix, rt)
			continue
		}
		if isDateOrTimestampLikePair(rt, lt) {
			if movedTime, exactTZ := isMovedClockTimePairExact(prefix, rt, lt, opts); movedTime && exactTZ {
				s.addTimeField(prefix, rt, lt, true)
				continue
			}
			if dv, isDated, _ := dynamicval.MatchDatedTextVerdict(rt, lt, opts); isDated && dv == dynamicval.VerdictAppMinted {
				s.addTimeField(prefix, rt, lt, true)
				continue
			}
			return s.refuse(refuseDynamicValDifferent, prefix)
		}
		return s.refuse(refuseDynamicValDifferent, prefix)
	}
	if !matchedAny {
		s.addField(prefix, "whitespace")
	}
	return true
}

func (s *dynamicEvalState) evalPlainTextBody(prefix string, recBytes, liveBytes []byte, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	if !isUTF8Text(recBytes) || !isUTF8Text(liveBytes) {
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(prefix, "non-UTF-8 request body")
	}
	recText := strings.TrimSpace(string(recBytes))
	liveText := strings.TrimSpace(string(liveBytes))
	if recText == liveText {
		s.addField(prefix, "whitespace")
		return true
	}
	if recText == "" || liveText == "" {
		return s.refuse(refuseDynamicValDifferent, prefix)
	}
	if s.marks.allowsDiff(prefix, recText, liveText) {
		if !s.learnedMarkAllowsDiff(prefix, recText, liveText) {
			return s.refuse(refuseDynamicValDifferent, prefix)
		}
		return s.noteMarkedNoiseExcuse(prefix)
	}
	multiWord := strings.ContainsAny(recText, " \t\r\n") && strings.ContainsAny(liveText, " \t\r\n")
	// Ask dynamicval on the whole text first (scans up to 256 KiB for Rule-1
	// known server-answer tokens). For multi-word plain text, only accept a
	// whole-text AppMinted verdict here; let evalPlainTextTokens judge
	// token-by-token so a single differing UUID, date, measured duration, or
	// <=4-digit number inside surrounding unchanged words is still excused
	// while any differing or added word is refused.
	verdict, kind, _ := dynamicval.MatchFieldValueVerdict(prefix, recText, liveText, opts)
	switch {
	case verdict == dynamicval.VerdictDifferent:
		if !multiWord {
			return s.refuse(refuseDynamicValDifferent, prefix)
		}
	case verdict == dynamicval.VerdictAppMinted || (verdict == dynamicval.VerdictUnclear && kind == dynamicval.KindMeasured):
		if verdict == dynamicval.VerdictAppMinted && shouldEchoDynamicKind(prefix, kind) {
			s.addPair(recText, liveText)
		}
		if kind == dynamicval.KindTimestamp {
			s.addTimeField(prefix, recText, liveText, true)
		} else {
			s.addField(prefix, recText)
		}
		return true
	}
	if len(recBytes) > maxDynamicTextBytes || len(liveBytes) > maxDynamicTextBytes {
		if strings.ContainsRune(recText, '\n') && strings.ContainsRune(liveText, '\n') {
			rLines := strings.Split(recText, "\n")
			lLines := strings.Split(liveText, "\n")
			if len(rLines) == len(lLines) {
				var diffIdx []int
				for i := range rLines {
					if rLines[i] != lLines[i] {
						diffIdx = append(diffIdx, i)
						if len(diffIdx) > 16 {
							break
						}
					}
				}
				if len(diffIdx) > 0 && len(diffIdx) <= 16 {
					for _, idx := range diffIdx {
						linePath := prefix + ".line[" + strconv.Itoa(idx) + "]"
						if !s.evalPlainTextTokens(linePath, strings.TrimSpace(rLines[idx]), strings.TrimSpace(lLines[idx]), opts, bindings) {
							return false
						}
					}
					return true
				}
			}
		}
		if !s.allowUnclear {
			return false
		}
		return s.markUnclear(prefix, "plain-text body exceeds dynamic diff cap")
	}
	return s.evalPlainTextTokens(prefix, recText, liveText, opts, bindings)
}

// extractEmbeddedURLs returns all http:// and https:// URL substrings found in
// text, stopping at whitespace or enclosing markup/punctuation delimiters.
func extractEmbeddedURLs(text string) []string {
	var out []string
	i := 0
	for i < len(text) {
		idxHTTP := strings.Index(text[i:], "http://")
		idxHTTPS := strings.Index(text[i:], "https://")
		var idx int
		switch {
		case idxHTTP >= 0 && idxHTTPS >= 0:
			if idxHTTP < idxHTTPS {
				idx = idxHTTP
			} else {
				idx = idxHTTPS
			}
		case idxHTTP >= 0:
			idx = idxHTTP
		case idxHTTPS >= 0:
			idx = idxHTTPS
		default:
			return out
		}
		start := i + idx
		end := start
		for end < len(text) {
			c := text[end]
			if c <= ' ' || c == '"' || c == '\'' || c == '<' || c == '>' || c == ')' || c == ']' || c == '}' {
				break
			}
			end++
		}
		raw := strings.TrimRight(text[start:end], ".,;:!?")
		if raw != "" {
			out = append(out, raw)
		}
		i = end
	}
	return out
}

// scanUnclearTextForURLsAndEchoes handles whole text values that dynamicval
// already judged Unclear: cut words, numbers, dates, or differing word counts
// NEVER refuse. Only a Different inside an embedded URL refuses; aligned
// differing tokens are scanned purely to harvest app-made echo pairs.
func (s *dynamicEvalState) scanUnclearTextForURLsAndEchoes(prefix, recText, liveText, reason string, opts dynamicval.Options, bindings dynamicBindingSnapshot) bool {
	recURLs := extractEmbeddedURLs(recText)
	liveURLs := extractEmbeddedURLs(liveText)
	if len(recURLs) > 0 && len(recURLs) == len(liveURLs) {
		for i := range recURLs {
			if recURLs[i] == liveURLs[i] {
				continue
			}
			if !s.evalURLValue(prefix+".url", recURLs[i], liveURLs[i], opts, bindings) {
				return false
			}
		}
	}
	// Best-effort echo pair harvest on aligned differing tokens (never refuses).
	rToks := strings.Fields(recText)
	lToks := strings.Fields(liveText)
	if len(rToks) == len(lToks) {
		for i := range rToks {
			if rToks[i] == lToks[i] {
				continue
			}
			rt, lt := trimMatchingPunctuation(rToks[i], lToks[i])
			if rt == "" || lt == "" || rt == lt || strings.HasPrefix(rt, "http://") || strings.HasPrefix(rt, "https://") {
				continue
			}
			if ri, li := strings.IndexByte(rt, '='), strings.IndexByte(lt, '='); ri > 0 && ri == li &&
				rt[:ri+1] == lt[:li+1] && isLabelWord(rt[:ri]) {
				rt, lt = rt[ri+1:], lt[li+1:]
			}
			if rt == "" || lt == "" || rt == lt {
				continue
			}
			if v, kind, _ := dynamicval.MatchFieldValueVerdict(prefix, rt, lt, opts); v == dynamicval.VerdictAppMinted && shouldEchoDynamicKind(prefix, kind) {
				s.addPair(rt, lt)
			}
		}
	}
	if len(recText) >= 12 &&
		!dynamicval.IsCredentialFieldName(prefix) &&
		!isTimestampLikeString(recText) &&
		!isJWTLike(recText) &&
		!isPHCPasswordHash(recText) {
		s.addEchoOnlyPair(recText, liveText)
	}
	s.hasOverlapText = true
	s.noteUnclear(prefix, reason)
	s.addField(prefix, "unclear")
	return true
}

type dynMatchOutcome struct {
	matched            bool
	liveIdx            int
	rememberedHits     int
	anyUnclear         bool
	plainWordCrossPair bool
	dynDiffs           int
}

type bipartiteStatus uint8

const (
	bipartiteNoMatch bipartiteStatus = iota
	bipartiteMatched
	bipartiteBudget
)

type bipartiteEdge struct {
	lIdx int
	out  dynMatchOutcome
}

// matchBipartiteOutcomes computes a complete 1-to-1 matching between nR
// recorded and nL live elements (nR == nL), returning bipartiteMatched,
// bipartiteNoMatch, or bipartiteBudget when pair-check/DFS caps are hit.
func matchBipartiteOutcomes(
	nR, nL int,
	pairFn func(ri, lj int) dynMatchOutcome,
	canceled func() bool,
) ([]dynMatchOutcome, bipartiteStatus) {
	if nR != nL || nR <= 0 {
		return nil, bipartiteNoMatch
	}
	adj := make([][]bipartiteEdge, nR)
	liveHasEdge := make([]bool, nL)
	pairChecks := 0
	for ri := 0; ri < nR; ri++ {
		if canceled != nil && canceled() {
			return nil, bipartiteBudget
		}
		for lj := 0; lj < nL; lj++ {
			pairChecks++
			if pairChecks > maxBipartitePairChecks || (canceled != nil && canceled()) {
				return nil, bipartiteBudget
			}
			sub := pairFn(ri, lj)
			if !sub.matched {
				continue
			}
			adj[ri] = append(adj[ri], bipartiteEdge{lIdx: lj, out: sub})
			liveHasEdge[lj] = true
		}
		if len(adj[ri]) == 0 {
			return nil, bipartiteNoMatch
		}
		for a := 1; a < len(adj[ri]); a++ {
			cur := adj[ri][a]
			b := a - 1
			for b >= 0 && bipartiteEdgeBetter(cur.out, adj[ri][b].out) {
				adj[ri][b+1] = adj[ri][b]
				b--
			}
			adj[ri][b+1] = cur
		}
	}
	for lj := 0; lj < nL; lj++ {
		if !liveHasEdge[lj] {
			return nil, bipartiteNoMatch
		}
	}

	matchL := make([]int, nL)
	for lj := range matchL {
		matchL[lj] = -1
	}
	matchedR := make([]bool, nR)
	matchEdge := make([]dynMatchOutcome, nR)

	for ri := 0; ri < nR; ri++ {
		for _, e := range adj[ri] {
			if matchL[e.lIdx] < 0 {
				matchL[e.lIdx] = ri
				matchedR[ri] = true
				matchEdge[ri] = e.out
				break
			}
		}
	}

	visited := make([]int, nL)
	visitGen := 0
	dfsSteps := 0
	hitBudget := false
	var dfs func(ri int) bool
	dfs = func(ri int) bool {
		if canceled != nil && canceled() {
			hitBudget = true
			return false
		}
		for _, e := range adj[ri] {
			dfsSteps++
			if dfsSteps > maxBipartiteDFSSteps || (canceled != nil && canceled()) {
				hitBudget = true
				return false
			}
			if visited[e.lIdx] == visitGen {
				continue
			}
			visited[e.lIdx] = visitGen
			if matchL[e.lIdx] < 0 || dfs(matchL[e.lIdx]) {
				matchL[e.lIdx] = ri
				matchEdge[ri] = e.out
				return true
			}
		}
		return false
	}

	for ri := 0; ri < nR; ri++ {
		if matchedR[ri] {
			continue
		}
		visitGen++
		if !dfs(ri) {
			if hitBudget {
				return nil, bipartiteBudget
			}
			return nil, bipartiteNoMatch
		}
	}
	return matchEdge, bipartiteMatched
}

func bipartiteEdgeBetter(a, b dynMatchOutcome) bool {
	if a.plainWordCrossPair != b.plainWordCrossPair {
		return !a.plainWordCrossPair
	}
	if a.rememberedHits != b.rememberedHits {
		return a.rememberedHits > b.rememberedHits
	}
	if a.anyUnclear != b.anyUnclear {
		return !a.anyUnclear
	}
	return a.dynDiffs < b.dynDiffs
}

func trimMatchingPunctuation(a, b string) (string, string) {
	for len(a) > 1 && len(b) > 1 {
		la, lb := a[len(a)-1], b[len(b)-1]
		if la == lb && strings.ContainsRune(".,;:!?)\"'}>", rune(la)) {
			a, b = a[:len(a)-1], b[:len(b)-1]
			continue
		}
		break
	}
	for len(a) > 1 && len(b) > 1 {
		fa, fb := a[0], b[0]
		if fa == fb && strings.ContainsRune("(\"'<{", rune(fa)) {
			a, b = a[1:], b[1:]
			continue
		}
		break
	}
	return a, b
}

// applyDynamicEchoes returns a fresh copy of served with any matched dynamic
// recorded values that appear in HTTPResp.Body or HTTPResp.Header substituted
// with their live counterparts in ONE token-bounded pass (never chaining pairs
// like 23->24 and 24->25) and with JSON string escaping when writing into JSON
// answers. The original pooled mock is never mutated.
func applyDynamicEchoes(logger *zap.Logger, served *models.Mock, pairs []dynamicEchoPair) (*models.Mock, int) {
	if served == nil || served.Spec.HTTPResp == nil || len(pairs) == 0 {
		return served, 0
	}
	resp := served.Spec.HTTPResp
	sortedPairs := make([]dynamicEchoPair, 0, len(pairs))
	seenRec := make(map[string]bool, len(pairs))
	for _, p := range pairs {
		if p.recorded == "" || p.live == "" || p.recorded == p.live || seenRec[p.recorded] {
			continue
		}
		seenRec[p.recorded] = true
		sortedPairs = append(sortedPairs, p)
	}
	if len(sortedPairs) == 0 {
		return served, 0
	}
	sort.SliceStable(sortedPairs, func(i, j int) bool {
		return len(sortedPairs[i].recorded) > len(sortedPairs[j].recorded)
	})

	respMT := mediaTypeKey(headerValue(resp.Header, "Content-Type"))
	jsonResp := respMT == "application/json" || strings.HasSuffix(respMT, "+json") || variables.IsJSONDoc(resp.Body)

	matchedPairs := make([]bool, len(sortedPairs))
	newBody := replaceTokensSinglePass(resp.Body, sortedPairs, jsonResp, matchedPairs)

	replaceHeader := func(s string) string {
		return replaceTokensSinglePass(s, sortedPairs, false, matchedPairs)
	}
	var newHeader map[string]string
	var newLineLengths models.HeaderLineLengths
	changedHeaders := make(map[string]bool)
	for hk, hv := range resp.Header {
		replaced, updatedLens := replaceHeaderPreservingLineLengthsFn(hv, resp.HeaderLineLengths[hk], replaceHeader)
		if replaced != hv {
			if newHeader == nil {
				newHeader = maps.Clone(resp.Header)
			}
			newHeader[hk] = replaced
			changedHeaders[strings.ToLower(hk)] = true
			if updatedLens != nil {
				if newLineLengths == nil {
					newLineLengths = cloneHeaderLineLengths(resp.HeaderLineLengths)
				}
				newLineLengths[hk] = updatedLens
			}
		}
	}
	echoed := 0
	for _, m := range matchedPairs {
		if m {
			echoed++
		}
	}
	if newBody == resp.Body && len(changedHeaders) == 0 {
		return served, 0
	}

	if newHeader == nil {
		newHeader = maps.Clone(resp.Header)
	}
	note := served.Spec.Metadata[models.MetadataBodyDigestsKey]
	if newBody != resp.Body {
		for k, v := range resp.Header {
			lk := strings.ToLower(k)
			if changedHeaders[lk] || !bodydigest.IsHeader(lk) {
				continue
			}
			if of, ok := bodydigest.Form(lk, v, resp.Body); ok {
				newHeader[k] = of(newBody)
				continue
			}
			if bodydigest.Noted(note, lk) {
				continue
			}
			if logger != nil {
				logger.Debug("dynamic echo changed response body; digest header left as recorded",
					zap.String("mock", served.Name), zap.String("header", k))
			}
		}
	}

	out := served.ShallowCopy()
	rc := *resp
	rc.Body = newBody
	rc.Header = newHeader
	if newLineLengths != nil {
		rc.HeaderLineLengths = newLineLengths
	}
	out.Spec.HTTPResp = &rc
	if trimmed := bodydigest.Without(note, changedHeaders); trimmed != note {
		meta := make(map[string]string, len(served.Spec.Metadata))
		for k, v := range served.Spec.Metadata {
			meta[k] = v
		}
		if trimmed == "" {
			delete(meta, models.MetadataBodyDigestsKey)
		} else {
			meta[models.MetadataBodyDigestsKey] = trimmed
		}
		out.Spec.Metadata = meta
	}
	return out, echoed
}

func isEchoWordByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '-' || b == '_'
}

func jsonEscapeStringContent(s string) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) < 2 {
		return s
	}
	return string(b[1 : len(b)-1])
}

// replaceTokensSinglePass substitutes all pairs in ONE left-to-right pass on
// whole-token boundaries (longest recorded token first at each offset), so
// pairs never chain (23->24 and 24->25 never turn 23 into 25). When jsonMode
// is true, replacements inside JSON string literals are JSON-escaped so quotes,
// backslashes, and control characters preserve valid JSON.
func replaceTokensSinglePass(s string, pairs []dynamicEchoPair, jsonMode bool, matchedPairs []bool) string {
	if s == "" || len(pairs) == 0 {
		return s
	}
	// Quick pre-check: if none of the recorded tokens appear anywhere in s,
	// return s with zero allocations.
	type compiledPair struct {
		idx     int
		rawRec  string
		escRec  string
		rawLive string
		escLive string
	}
	active := make([]compiledPair, 0, len(pairs))
	for i, p := range pairs {
		escRec := p.recorded
		if jsonMode {
			escRec = jsonEscapeStringContent(p.recorded)
		}
		if !strings.Contains(s, p.recorded) && (escRec == p.recorded || !strings.Contains(s, escRec)) {
			continue
		}
		escLive := p.live
		if jsonMode {
			escLive = jsonEscapeStringContent(p.live)
		}
		active = append(active, compiledPair{
			idx:     i,
			rawRec:  p.recorded,
			escRec:  escRec,
			rawLive: p.live,
			escLive: escLive,
		})
	}
	if len(active) == 0 {
		return s
	}

	var sb strings.Builder
	written := 0
	inJSONStr := false
	escaped := false

	for i := 0; i < len(s); {
		if jsonMode {
			if inJSONStr {
				if escaped {
					escaped = false
					i++
					continue
				}
				if s[i] == '\\' {
					escaped = true
					i++
					continue
				}
				if s[i] == '"' {
					inJSONStr = false
					i++
					continue
				}
			} else if s[i] == '"' {
				inJSONStr = true
				i++
				continue
			}
		}
		matched := false
		for _, cp := range active {
			rec := cp.rawRec
			live := cp.rawLive
			if jsonMode && inJSONStr {
				rec = cp.escRec
				live = cp.escLive
			}
			n := len(rec)
			if n == 0 || i+n > len(s) || s[i:i+n] != rec {
				continue
			}
			leftOK := i == 0 || !isEchoWordByte(s[i-1])
			rightOK := i+n == len(s) || !isEchoWordByte(s[i+n])
			if !leftOK || !rightOK {
				continue
			}
			if written == 0 {
				sb.Grow(len(s) + 16)
			}
			sb.WriteString(s[written:i])
			sb.WriteString(live)
			written = i + n
			i += n
			if matchedPairs != nil && cp.idx < len(matchedPairs) {
				matchedPairs[cp.idx] = true
			}
			matched = true
			break
		}
		if !matched {
			i++
		}
	}
	if written == 0 {
		return s
	}
	sb.WriteString(s[written:])
	return sb.String()
}

func replaceHeaderPreservingLineLengthsFn(val string, lengths []int, replaceFn func(string) string) (string, []int) {
	if len(lengths) < 2 {
		return replaceFn(val), nil
	}
	lines, ok := splitRecordedHeaderLines(val, lengths)
	if !ok {
		return replaceFn(val), nil
	}
	newLens := make([]int, len(lines))
	changed := false
	for i, line := range lines {
		rep := replaceFn(line)
		if rep != line {
			changed = true
		}
		lines[i] = rep
		newLens[i] = len(rep)
	}
	if !changed {
		return val, nil
	}
	return strings.Join(lines, ","), newLens
}

func splitRecordedHeaderLines(value string, lengths []int) ([]string, bool) {
	if len(lengths) < 2 {
		return nil, false
	}
	lines := make([]string, 0, len(lengths))
	pos := 0
	for i, n := range lengths {
		if n < 0 || n > len(value)-pos {
			return nil, false
		}
		lines = append(lines, value[pos:pos+n])
		pos += n
		if i == len(lengths)-1 {
			break
		}
		if pos >= len(value) || value[pos] != ',' {
			return nil, false
		}
		pos++
	}
	if pos != len(value) {
		return nil, false
	}
	return lines, true
}

func cloneHeaderLineLengths(src models.HeaderLineLengths) models.HeaderLineLengths {
	if src == nil {
		return nil
	}
	out := make(models.HeaderLineLengths, len(src))
	for k, v := range src {
		out[k] = slices.Clone(v)
	}
	return out
}

// isPlainWordForListPairing reports whether s is a plain word or short
// delimiter-separated plain-word label (e.g. "pending", "shipped", "Active",
// "IN_PROGRESS", "in-progress") with zero digits, so an unordered list search
// never pairs a plain status/label word with an ID, token, or timestamp.
func isPlainWordForListPairing(s string) bool {
	if len(s) == 0 || len(s) > 48 {
		return false
	}
	words := 0
	inWord := false
	wordStart := 0
	checkToken := func(tok string) bool {
		if len(tok) == 0 {
			return false
		}
		allLower, allUpper, titleCase := true, true, true
		idx := 0
		for _, r := range tok {
			if !unicode.IsLetter(r) {
				return false
			}
			if unicode.IsUpper(r) {
				allLower = false
				if idx > 0 {
					titleCase = false
				}
			} else if unicode.IsLower(r) {
				allUpper = false
				if idx == 0 {
					titleCase = false
				}
			} else {
				return false
			}
			idx++
		}
		return idx > 0 && (allLower || allUpper || titleCase)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '_' || c == '-' {
			if !inWord {
				return false
			}
			if !checkToken(s[wordStart:i]) {
				return false
			}
			words++
			if words > 4 {
				return false
			}
			inWord = false
			continue
		}
		if !inWord {
			inWord = true
			wordStart = i
		}
	}
	if !inWord || !checkToken(s[wordStart:]) {
		return false
	}
	return true
}

func stringSliceHasPlainWord(ss []string) bool {
	for _, v := range ss {
		if isPlainWordForListPairing(v) {
			return true
		}
	}
	return false
}

func anySliceDiffHasPlainWord(rv, lv []interface{}) bool {
	rHas, lHas := false, false
	for i := range rv {
		rs, okR := rv[i].(string)
		ls, okL := lv[i].(string)
		if okR && okL && rs == ls {
			continue
		}
		if okR && isPlainWordForListPairing(rs) {
			rHas = true
		}
		if okL && isPlainWordForListPairing(ls) {
			lHas = true
		}
	}
	return rHas && lHas
}

func indexedAnySliceHasPlainWord(vals []interface{}, idxs []int) bool {
	for _, idx := range idxs {
		if sv, ok := vals[idx].(string); ok && isPlainWordForListPairing(sv) {
			return true
		}
	}
	return false
}

// httpListElementMovedDatesFromDiffs collects live calendar dates moved inside
// JSON list elements keyed by the element prefix up to the last ']'. Returns
// nil (zero allocations) when no list-element date moved.
func httpListElementMovedDatesFromDiffs(diffs []strictField) map[string]time.Time {
	var out map[string]time.Time
	for _, f := range diffs {
		p := f.diff.Path
		idx := strings.LastIndexByte(p, ']')
		if idx < 0 {
			continue
		}
		rv := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		lv := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual))
		if rv == "" || lv == "" || rv == lv {
			continue
		}
		rd, rok := httpParseCalendarDate(rv)
		ld, lok := httpParseCalendarDate(lv)
		if rok && lok && !rd.Equal(ld) {
			if out == nil {
				out = make(map[string]time.Time, 2)
			}
			out[p[:idx+1]] = ld
		}
	}
	return out
}

// weekdayMovedDateFor returns the moved calendar date applicable to fieldPath.
// A weekday inside a list element only follows a moved date in that SAME list
// element, never a date outside it.
func (s *dynamicEvalState) weekdayMovedDateFor(fieldPath string) (time.Time, bool) {
	if idx := strings.LastIndexByte(fieldPath, ']'); idx >= 0 {
		if len(s.listElemMovedDates) == 0 {
			return time.Time{}, false
		}
		dt, ok := s.listElemMovedDates[fieldPath[:idx+1]]
		return dt, ok
	}
	if s.hasLiveMovedDate {
		return s.liveMovedDate, true
	}
	return time.Time{}, false
}
