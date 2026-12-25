package mock

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"

	"go.keploy.io/server/v3/pkg/models"
)

// WHO NAMES A TEST'S REPEATED READS.
//
// Exact serving answers a test's repeated read once more than recorded, and
// does not charge one of its recordings left unmade, only when the replay
// names it (models.ScopeTableReq.RepeatReads) and its recordings prove it one
// read with one answer (httpint.RepeatReadOf, under the header noise the
// agent matches the set's calls with). Which reads a replay names is
// the namer's to decide (RegisterRepeatReadNamer): keploy enterprise
// registers one, which also says each read in the test's keploy.lock entry
// and leaves out the endpoints a keploy.yml lists as never repeated. keploy
// alone registers none: it names no read, and serves every test its exact
// count.

// RepeatReadNamer names the repeated reads of each test of mock set set that
// a replay serves under the proven switch. noise is the header noise the
// agent matches the set's calls with (httpint.NewRepeatReadNoise), which a
// read's proof (httpint.RepeatReadOf) excuses and no other. owned is, by
// test ID, the test's own recordings the agent holds, in the order its
// mapping lists them. It returns each test's reads by test ID; a read naming
// a recording owned does not hold for its test is not sent.
//
// Contract: when HTTP payloads are stored on disk, namedRepeatReads hydrates
// on-disk HTTP mocks in bounded chunks, compacts large response bodies
// (> 4 KiB) and unique large request bodies (> 4 KiB) to collision-resistant
// salted SHA-256 digests so raw bodies are dropped for GC, and invokes
// RepeatReadNamer once per set whenever the compacted set fits within
// repeatReadScopeBudget (16 MiB). Only when compacted retained bytes exceed
// repeatReadScopeBudget does namedRepeatReads split calls across batches;
// implementations should still avoid relying on seeing all tests in one call
// and keep any per-set configuration warning idempotent.
type RepeatReadNamer func(set string, noise httpint.RepeatReadNoise, owned map[string][]*models.Mock) map[string][]models.RepeatRead

// repeatReadHydrateBudget bounds the raw on-disk HTTP document bytes read back
// in a single models.WithPayloads call before compacting large response bodies
// and unique large request bodies and dropping raw payloads for GC.
var repeatReadHydrateBudget int64 = 16 << 20

// repeatReadScopeBudget bounds the compacted in-memory bytes retained across
// tests before invoking RepeatReadNamer. Response-heavy sets (even 200+ MiB)
// compact to well under 1 MiB and invoke RepeatReadNamer once per set.
var repeatReadScopeBudget int64 = 16 << 20

const repeatReadCompactThreshold = 4 << 10

var streamBodyPresentSentinel = []models.HTTPStreamChunk{{}}

var repeatReadNamer struct {
	mu  sync.RWMutex
	reg *RepeatReadNamer
}

// RegisterRepeatReadNamer makes n name each replayed test's repeated reads. One
// registration: a second panics, as does a nil n. The returned function
// removes it (tests); it removes only the registration it returned.
func RegisterRepeatReadNamer(n RepeatReadNamer) (unregister func()) {
	if n == nil {
		panic("mock.RegisterRepeatReadNamer: a nil namer")
	}
	repeatReadNamer.mu.Lock()
	defer repeatReadNamer.mu.Unlock()
	if repeatReadNamer.reg != nil {
		panic("mock.RegisterRepeatReadNamer: a namer is registered already")
	}
	reg := &n
	repeatReadNamer.reg = reg
	return func() {
		repeatReadNamer.mu.Lock()
		defer repeatReadNamer.mu.Unlock()
		if repeatReadNamer.reg == reg {
			repeatReadNamer.reg = nil
		}
	}
}

// namedRepeatReads is the repeated reads the registered namer names for set's
// tests (table: each test's own recordings the agent holds, by name), under
// noise, each keeping only reads of at least two of its test's own recordings;
// nil when no namer is registered or it names none. When mocks have payloads
// on disk (IndexTestSetMocks), HTTP mocks for tests with at least two HTTP
// mocks are read back in bounded chunks (repeatReadHydrateBudget), compacted
// immediately so raw response bodies are dropped for GC, and passed to the
// namer in a single call whenever compacted bytes fit within
// repeatReadScopeBudget; any read-back error is returned so the caller refuses
// rather than proceeding with missing repeat-read metadata.
func namedRepeatReads(ctx context.Context, set string, noise httpint.RepeatReadNoise, table map[string][]string, loaded []*models.Mock) (map[string][]models.RepeatRead, error) {
	repeatReadNamer.mu.RLock()
	reg := repeatReadNamer.reg
	repeatReadNamer.mu.RUnlock()
	if reg == nil {
		return nil, nil
	}
	byName := make(map[string]*models.Mock, len(loaded))
	for _, mk := range loaded {
		if mk != nil {
			byName[mk.Name] = mk
		}
	}
	owned := make(map[string][]*models.Mock, len(table))
	hasOnDiskHTTP := false
	for test, names := range table {
		httpCount := 0
		testOnDiskHTTP := false
		for _, n := range names {
			if mk, ok := byName[n]; ok {
				owned[test] = append(owned[test], mk)
				if mk.Kind == models.HTTP {
					httpCount++
					if mk.PayloadOnDisk() {
						testOnDiskHTTP = true
					}
				}
			}
		}
		if httpCount >= 2 && testOnDiskHTTP {
			hasOnDiskHTTP = true
		}
	}

	var out map[string][]models.RepeatRead
	collect := func(res map[string][]models.RepeatRead, scope map[string][]*models.Mock) {
		for test, reads := range res {
			own := make(map[string]bool, len(scope[test]))
			for _, mk := range scope[test] {
				own[mk.Name] = true
			}
			for _, r := range reads {
				if r.Name == "" || len(r.Mocks) < 2 || !allOwn(r.Mocks, own) {
					continue
				}
				if out == nil {
					out = map[string][]models.RepeatRead{}
				}
				out[test] = append(out[test], models.RepeatRead{Name: r.Name, Mocks: append([]string(nil), r.Mocks...)})
			}
		}
	}

	if !hasOnDiskHTTP {
		collect((*reg)(set, noise, owned), owned)
		return out, nil
	}

	var nonce [16]byte
	_, _ = rand.Read(nonce[:])

	tests := make([]string, 0, len(owned))
	for test := range owned {
		tests = append(tests, test)
	}
	sort.Strings(tests)

	hydrateBudget := repeatReadHydrateBudget
	scopeBudget := repeatReadScopeBudget

	scope := make(map[string][]*models.Mock, len(tests))
	var scopeBytes int64
	intern := map[[sha256.Size]byte]string{}
	countedIntern := map[[sha256.Size]byte]bool{}

	flushScope := func() {
		if len(scope) == 0 {
			return
		}
		collect((*reg)(set, noise, scope), scope)
		clear(scope)
		scopeBytes = 0
		clear(intern)
		clear(countedIntern)
	}

	var (
		pending      []repeatReadPendingMock
		pendingBytes int64
		pendingSlots []*repeatReadTestSlot
	)

	hydratePending := func() error {
		if len(pending) == 0 {
			return nil
		}
		rawMocks := make([]*models.Mock, len(pending))
		for i, pm := range pending {
			rawMocks[i] = pm.mock
		}
		resolved, _, err := models.WithPayloads(ctx, rawMocks)
		if err != nil {
			return formatRepeatReadHydrateErr(set, pending, err)
		}
		if len(resolved) != len(pending) {
			return formatRepeatReadHydrateCountErr(set, pending, len(resolved))
		}
		for i, pm := range pending {
			pm.slot.mks[pm.mockIdx] = compactHTTPRespForRepeatRead(nonce, resolved[i])
			pm.slot.hydratedCount++
		}
		pending = pending[:0]
		pendingBytes = 0

		remaining := pendingSlots[:0]
		for _, slot := range pendingSlots {
			if slot.hydratedCount < slot.onDiskCount {
				remaining = append(remaining, slot)
				continue
			}
			// Compact any already-in-memory HTTP responses in this test with
			// the same per-call nonce so in-memory and hydrated mocks compare
			// identically, then compact unique large request bodies and intern
			// repeated ones.
			ownBytes, deltaBytes := finalizeRepeatReadSlot(nonce, slot.mks, slot.hydratedIdx, intern, countedIntern)
			if len(scope) > 0 && scopeBudget > 0 && deltaBytes > 0 && scopeBytes+deltaBytes > scopeBudget {
				flushScope()
				scope[slot.name] = slot.mks
				scopeBytes = ownBytes
			} else {
				scope[slot.name] = slot.mks
				scopeBytes += deltaBytes
			}
			if scopeBudget > 0 && scopeBytes >= scopeBudget {
				flushScope()
			}
		}
		pendingSlots = remaining
		return nil
	}

	for _, test := range tests {
		mks := owned[test]
		httpCount := 0
		var onDiskIdx []int
		for i, mk := range mks {
			if mk.Kind == models.HTTP {
				httpCount++
				if mk.PayloadOnDisk() {
					onDiskIdx = append(onDiskIdx, i)
				}
			}
		}
		if httpCount < 2 || len(onDiskIdx) == 0 {
			scope[test] = mks
			continue
		}
		slot := &repeatReadTestSlot{
			name:        test,
			mks:         append([]*models.Mock(nil), mks...),
			hydratedIdx: onDiskIdx,
			onDiskCount: len(onDiskIdx),
		}
		pendingSlots = append(pendingSlots, slot)
		for _, idx := range onDiskIdx {
			mk := mks[idx]
			sz := int64(mk.PayloadDiskBytes())
			if sz <= 0 {
				sz = 1
			}
			if len(pending) > 0 && hydrateBudget > 0 && pendingBytes+sz > hydrateBudget {
				if err := hydratePending(); err != nil {
					return nil, err
				}
			}
			pending = append(pending, repeatReadPendingMock{
				slot:    slot,
				mockIdx: idx,
				mock:    mk,
			})
			pendingBytes += sz
			if hydrateBudget > 0 && pendingBytes >= hydrateBudget {
				if err := hydratePending(); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := hydratePending(); err != nil {
		return nil, err
	}
	flushScope()
	return out, nil
}

type repeatReadTestSlot struct {
	name          string
	mks           []*models.Mock
	hydratedIdx   []int
	onDiskCount   int
	hydratedCount int
}

type repeatReadPendingMock struct {
	slot    *repeatReadTestSlot
	mockIdx int
	mock    *models.Mock
}

func formatRepeatReadHydrateErr(set string, pending []repeatReadPendingMock, err error) error {
	var refusal *models.MockPayloadRefusal
	if errors.As(err, &refusal) && refusal.Mock != "" {
		for _, pm := range pending {
			if pm.mock != nil && pm.mock.Name == refusal.Mock {
				return fmt.Errorf("read back HTTP mock %q for test %q: %w", refusal.Mock, pm.slot.name, err)
			}
		}
	}
	if len(pending) == 1 {
		if mk := pending[0].mock; mk != nil && mk.Name != "" {
			return fmt.Errorf("read back HTTP mock %q for test %q: %w", mk.Name, pending[0].slot.name, err)
		}
		return fmt.Errorf("read back HTTP mocks for test %q: %w", pending[0].slot.name, err)
	}
	singleTest := pending[0].slot.name
	for _, pm := range pending[1:] {
		if pm.slot.name != singleTest {
			singleTest = ""
			break
		}
	}
	if singleTest != "" {
		return fmt.Errorf("read back HTTP mocks for test %q: %w", singleTest, err)
	}
	errMsg := err.Error()
	var matchedMock, matchedTest string
	matchCount := 0
	for _, pm := range pending {
		mk := pm.mock
		if mk == nil || mk.Name == "" {
			continue
		}
		if strings.Contains(errMsg, fmt.Sprintf("mock %q", mk.Name)) {
			matchedMock = mk.Name
			matchedTest = pm.slot.name
			matchCount++
		}
	}
	if matchCount == 1 {
		return fmt.Errorf("read back HTTP mock %q for test %q: %w", matchedMock, matchedTest, err)
	}
	return fmt.Errorf("read back %d HTTP mocks for set %q: %w", len(pending), set, err)
}

func formatRepeatReadHydrateCountErr(set string, pending []repeatReadPendingMock, got int) error {
	singleTest := pending[0].slot.name
	for _, pm := range pending[1:] {
		if pm.slot.name != singleTest {
			singleTest = ""
			break
		}
	}
	if singleTest != "" {
		return fmt.Errorf("read back HTTP mocks for test %q: got %d of %d mocks", singleTest, got, len(pending))
	}
	return fmt.Errorf("read back HTTP mocks for set %q: got %d of %d mocks", set, got, len(pending))
}

// compactRepeatReadBody replaces a large body with a collision-resistant,
// length- and nonce-salted SHA-256 digest tag. Two identical large bodies in
// the same namedRepeatReads call produce the same tag; a small uncompacted body
// cannot collide with the salted tag.
func compactRepeatReadBody(nonce [16]byte, s string) string {
	h := sha256.New()
	_, _ = h.Write(nonce[:])
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(s)))
	_, _ = h.Write(lenBuf[:])
	_, _ = io.WriteString(h, s)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return fmt.Sprintf("\x00keploy-rr-sha256:%x:%d:%x", nonce, len(s), sum)
}

// compactHTTPRespForRepeatRead returns a lightweight shallow copy of mk whose
// large HTTPResp.Body/Binary (> 4 KiB) are replaced with collision-resistant
// salted SHA-256 digests and unused raw buffers (HTTPReq.BodyRaw,
// HTTPResp.BodyRaw, HTTPResp.Marks, stream chunk details) are dropped for GC.
// httpint.RepeatReadOf and enterprise's repeatread.Name only read
// HTTPReq.Method/URL/Header/Body and HTTPResp.StatusCode/Header/Body/Binary
// plus len(StreamBody) > 0, never HTTPReq.BodyRaw.
func compactHTTPRespForRepeatRead(nonce [16]byte, mk *models.Mock) *models.Mock {
	if mk == nil || mk.Kind != models.HTTP {
		return mk
	}
	req := mk.Spec.HTTPReq
	resp := mk.Spec.HTTPResp
	needReq := req != nil && req.BodyRaw != nil
	needResp := resp != nil && (resp.BodyRaw != nil ||
		resp.Marks != nil ||
		len(resp.StreamBody) > 0 ||
		resp.BodySkipped ||
		len(resp.Body) > repeatReadCompactThreshold ||
		len(resp.Binary) > repeatReadCompactThreshold)
	if !needReq && !needResp {
		return mk
	}
	cp := *mk
	if needReq {
		reqCopy := *req
		reqCopy.BodyRaw = nil
		cp.Spec.HTTPReq = &reqCopy
	}
	if needResp {
		respCopy := *resp
		respCopy.BodyRaw = nil
		respCopy.Marks = nil
		if len(respCopy.StreamBody) > 0 {
			respCopy.StreamBody = streamBodyPresentSentinel
			respCopy.Body = ""
			respCopy.Binary = ""
		} else if respCopy.BodySkipped {
			respCopy.Body = ""
			respCopy.Binary = ""
		} else {
			if len(respCopy.Body) > repeatReadCompactThreshold {
				respCopy.Body = compactRepeatReadBody(nonce, respCopy.Body)
			}
			if len(respCopy.Binary) > repeatReadCompactThreshold {
				respCopy.Binary = compactRepeatReadBody(nonce, respCopy.Binary)
			}
		}
		cp.Spec.HTTPResp = &respCopy
	}
	return &cp
}

type repeatReadReqSig struct {
	method   models.Method
	url      string
	bodyHash [sha256.Size]byte
}

// finalizeRepeatReadSlot compacts any already-in-memory HTTP responses in mks
// with the same nonce, compacts single-occurrence large HTTPReq.Body (> 4 KiB)
// that can never form a repeated read in this test, interns repeated large
// HTTPReq.Body strings so duplicates share one backing string, and estimates
// the retained memory of the hydrated mocks (ownBytes for this test alone,
// deltaBytes excluding strings already counted in countedIntern).
func finalizeRepeatReadSlot(
	nonce [16]byte,
	mks []*models.Mock,
	hydratedIdx []int,
	intern map[[sha256.Size]byte]string,
	countedIntern map[[sha256.Size]byte]bool,
) (ownBytes int64, deltaBytes int64) {
	hydratedSet := make(map[int]bool, len(hydratedIdx))
	for _, idx := range hydratedIdx {
		hydratedSet[idx] = true
	}

	hasLargeReq := false
	for i, mk := range mks {
		if mk == nil || mk.Kind != models.HTTP {
			continue
		}
		if !hydratedSet[i] {
			mks[i] = compactHTTPRespForRepeatRead(nonce, mk)
			mk = mks[i]
		}
		if mk.Spec.HTTPReq != nil && len(mk.Spec.HTTPReq.Body) > repeatReadCompactThreshold {
			hasLargeReq = true
		}
	}

	var largeReqHashes map[int][sha256.Size]byte
	if hasLargeReq {
		counts := make(map[repeatReadReqSig]int)
		sigs := make(map[int]repeatReadReqSig)
		for i, mk := range mks {
			if mk == nil || mk.Kind != models.HTTP || mk.Spec.HTTPReq == nil || len(mk.Spec.HTTPReq.Body) <= repeatReadCompactThreshold {
				continue
			}
			q := mk.Spec.HTTPReq
			sig := repeatReadReqSig{
				method:   q.Method,
				url:      q.URL,
				bodyHash: sha256.Sum256([]byte(q.Body)),
			}
			sigs[i] = sig
			counts[sig]++
		}
		largeReqHashes = make(map[int][sha256.Size]byte, len(sigs))
		for i, sig := range sigs {
			mk := mks[i]
			q := mk.Spec.HTTPReq
			if counts[sig] == 1 {
				// Unique (Method, URL, Body) in this test: can never form a
				// repeated read (len >= 2) and cannot match any repeated call's
				// unproved[requestOf(q)], so compacting is lossless.
				cp := *mk
				reqCopy := *q
				reqCopy.Body = compactRepeatReadBody(nonce, q.Body)
				cp.Spec.HTTPReq = &reqCopy
				mks[i] = &cp
				continue
			}
			largeReqHashes[i] = sig.bodyHash
			if existing, ok := intern[sig.bodyHash]; ok && existing == q.Body {
				cp := *mk
				reqCopy := *q
				reqCopy.Body = existing
				cp.Spec.HTTPReq = &reqCopy
				mks[i] = &cp
			} else {
				intern[sig.bodyHash] = q.Body
			}
		}
	}

	ownSeenHash := map[[sha256.Size]byte]bool{}
	for _, idx := range hydratedIdx {
		mk := mks[idx]
		if mk == nil {
			continue
		}
		base := int64(512)
		if q := mk.Spec.HTTPReq; q != nil {
			base += int64(len(q.URL) + len(q.BodyRaw))
			for k, v := range q.Header {
				base += int64(len(k) + len(v) + 32)
			}
			if h, isLargeRepeated := largeReqHashes[idx]; isLargeRepeated {
				if !ownSeenHash[h] {
					ownSeenHash[h] = true
					ownBytes += int64(len(q.Body))
				}
				if !countedIntern[h] {
					countedIntern[h] = true
					deltaBytes += int64(len(q.Body))
				}
			} else {
				base += int64(len(q.Body))
			}
		}
		if a := mk.Spec.HTTPResp; a != nil {
			base += int64(len(a.Body) + len(a.Binary))
			for k, v := range a.Header {
				base += int64(len(k) + len(v) + 32)
			}
		}
		ownBytes += base
		deltaBytes += base
	}
	return ownBytes, deltaBytes
}

// allOwn reports whether every name is one own holds.
func allOwn(names []string, own map[string]bool) bool {
	for _, n := range names {
		if !own[n] {
			return false
		}
	}
	return true
}
