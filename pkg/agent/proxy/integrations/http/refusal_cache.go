package http

import (
	"crypto/sha256"
	"encoding/binary"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

const (
	httpRefusalCacheMaxEntries       = 4096
	httpEmptyOutsideCohortMaxEntries = 2048
)

type httpRefusalCacheSlot struct{ scopeRev uint64 }

type httpEmptyCohortKey struct {
	recGen          uint64
	stageGen        uint64
	outsideRev      uint64
	mutVer          uint64
	beforeFirstTest bool
	openOnly        bool
	narrowWrite     bool
	dynID           bool
	cohortKey       string
	method          string
	host            string
	destKey         string
}

type httpRefusalEntry struct {
	report models.MockMismatchReport
}

type httpRefusalCache struct {
	mutVer  atomic.Uint64
	slotKey httpRefusalCacheSlot

	mu           sync.RWMutex
	hooked       bool
	entries      map[[32]byte]httpRefusalEntry
	emptyCohorts map[httpEmptyCohortKey]struct{}
}

func (c *httpRefusalCache) clear() {
	c.mutVer.Add(1)
	c.mu.Lock()
	c.hooked = false
	c.entries = nil
	c.emptyCohorts = nil
	c.mu.Unlock()
}

func (c *httpRefusalCache) armWhenRestaged(base integrations.MockMemDb) {
	c.mu.Lock()
	if c.hooked {
		c.mu.Unlock()
		return
	}
	c.hooked = true
	c.mu.Unlock()
	// Always register WhenRestaged outside any mutex lock to avoid lock-order
	// inversion with store restaging locks.
	integrations.WhenRestaged(base, c.slotKey, func() {
		c.clear()
	})
}

// httpCompareBypassFastPaths is toggled exclusively by differential fast-vs-full
// tests (via export_test.go) to disable all fast indexes, shortcuts, memos, and
// refusal caching when running the full-path reference arm.
var httpCompareBypassFastPaths atomic.Bool

func httpRefusalCacheFor(db integrations.MockMemDb) (*httpRefusalCache, bool) {
	if httpCompareBypassFastPaths.Load() {
		return nil, false
	}
	base, ok := cacheKeyBase(db)
	if !ok {
		return nil, false
	}
	slot := httpRefusalCacheSlot{scopeRev: httpScopedKeepRev(db)}
	raw, kept := integrations.Keep(base, slot, func() any {
		return &httpRefusalCache{slotKey: slot}
	})
	if !kept {
		return nil, false
	}
	c := raw.(*httpRefusalCache)
	c.armWhenRestaged(base)
	return c, true
}

// bumpHTTPRefusalCacheVersion invalidates cached HTTP refusals and empty-cohort
// hints on the store whenever an HTTP mock is claimed or served outside a test.
func bumpHTTPRefusalCacheVersion(db integrations.MockMemDb) {
	base, ok := cacheKeyBase(db)
	if !ok {
		return
	}
	slot := httpRefusalCacheSlot{scopeRev: httpScopedKeepRev(db)}
	raw, kept := integrations.Keep(base, slot, func() any {
		return &httpRefusalCache{slotKey: slot}
	})
	if !kept {
		return
	}
	raw.(*httpRefusalCache).mutVer.Add(1)
}

func httpEmptyCohortKeyFor(
	db integrations.MockMemDb,
	cohortKey string,
	method string,
	live destination,
	openOnly bool,
	narrowWrite bool,
	dynID bool,
) (httpEmptyCohortKey, *httpRefusalCache, bool) {
	c, ok := httpRefusalCacheFor(db)
	if !ok || cohortKey == "" {
		return httpEmptyCohortKey{}, nil, false
	}
	recGen, hasRec := integrations.RecordedSetGenOf(db)
	if !hasRec || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return httpEmptyCohortKey{}, nil, false
	}
	stageGen, _ := integrations.StagingGenerationOf(db, models.HTTP)
	outsideRev, _ := integrations.OutsidePoolRevision(db, models.HTTP)
	k := httpEmptyCohortKey{
		recGen:          recGen,
		stageGen:        stageGen,
		outsideRev:      outsideRev,
		mutVer:          c.mutVer.Load(),
		beforeFirstTest: !isOutsideCallInGap(db),
		openOnly:        openOnly,
		narrowWrite:     narrowWrite,
		dynID:           dynID,
		cohortKey:       cohortKey,
		method:          method,
		host:            strings.ToLower(strings.TrimSpace(live.host)),
		destKey:         strings.ToLower(strings.TrimSpace(live.key)),
	}
	return k, c, true
}

func (c *httpRefusalCache) isCohortOutsideEmpty(k httpEmptyCohortKey) bool {
	c.mu.RLock()
	_, hit := c.emptyCohorts[k]
	c.mu.RUnlock()
	return hit
}

func (c *httpRefusalCache) markCohortOutsideEmpty(k httpEmptyCohortKey) {
	c.mu.Lock()
	if c.emptyCohorts == nil {
		c.emptyCohorts = make(map[httpEmptyCohortKey]struct{}, 16)
	} else if len(c.emptyCohorts) >= httpEmptyOutsideCohortMaxEntries {
		clear(c.emptyCohorts)
	}
	c.emptyCohorts[k] = struct{}{}
	c.mu.Unlock()
}

func httpRefusalCacheKeyFor(
	db integrations.MockMemDb,
	input *req,
	live destination,
	exactForCall bool,
	outsideForCall bool,
	opts models.OutgoingOptions,
	headerNoise map[string][]string,
	bodyNoise map[string][]string,
	urlNoise []string,
) ([32]byte, *httpRefusalCache, bool) {
	var zero [32]byte
	if db == nil || input == nil || input.url == nil {
		return zero, nil, false
	}
	c, ok := httpRefusalCacheFor(db)
	if !ok {
		return zero, nil, false
	}
	recGen, hasRec := integrations.RecordedSetGenOf(db)
	if !hasRec || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return zero, nil, false
	}
	stageGen, _ := integrations.StagingGenerationOf(db, models.HTTP)
	outsideRev, _ := integrations.OutsidePoolRevision(db, models.HTTP)
	openTest := ""
	if sv, hasSV := integrations.SequenceViewOf(db); hasSV {
		openTest = sv.Test
	}
	beforeFirst := integrations.MarkCallRound(db).BeforeFirstTest()
	mutVer := c.mutVer.Load()

	var buf [8]byte
	h := sha256.New()
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		_, _ = h.Write(buf[:])
	}
	writeBool := func(b bool) {
		if b {
			_, _ = h.Write([]byte{1})
		} else {
			_, _ = h.Write([]byte{0})
		}
	}
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		_, _ = h.Write([]byte(s))
	}

	writeU64(recGen)
	writeU64(stageGen)
	writeU64(outsideRev)
	writeU64(mutVer)
	writeStr(openTest)
	writeBool(beforeFirst)
	writeBool(exactForCall)
	writeBool(outsideForCall)
	writeBool(provenswitch.On())
	writeBool(integrations.MockReplaySession(db))
	writeBool(integrations.ExactServing(db))
	writeBool(opts.NoiseStrict())
	writeBool(opts.NoiseDetection())
	writeBool(!opts.DisableAutoURLDynamic)
	writeBool(!opts.DisableStatefulMocks)
	writeBool(!opts.DisableMockCorrelation)
	writeBool(hasURLRedaction())
	writeU64(urlRedactionEpoch.Load())

	writeStr(input.method)
	writeStr(strings.ToLower(strings.TrimSpace(live.host)))
	writeStr(strings.ToLower(strings.TrimSpace(live.key)))
	writeStr(input.url.Path)
	writeStr(input.url.RawQuery)
	writeU64(uint64(len(input.body)))
	_, _ = h.Write(input.body)

	if len(input.header) > 0 {
		hKeys := make([]string, 0, len(input.header))
		norm := make(map[string]string, len(input.header))
		for hk, vs := range input.header {
			lk := strings.ToLower(hk)
			if _, seen := norm[lk]; !seen {
				hKeys = append(hKeys, lk)
				norm[lk] = strings.Join(vs, "\x00")
			} else {
				norm[lk] += "\x00" + strings.Join(vs, "\x00")
			}
		}
		sort.Strings(hKeys)
		writeU64(uint64(len(hKeys)))
		for _, lk := range hKeys {
			writeStr(lk)
			writeStr(norm[lk])
		}
	} else {
		writeU64(0)
	}

	writeNoiseMap := func(m map[string][]string) {
		if len(m) == 0 {
			writeU64(0)
			return
		}
		ks := make([]string, 0, len(m))
		for k := range m {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		writeU64(uint64(len(ks)))
		for _, k := range ks {
			writeStr(k)
			vs := m[k]
			writeU64(uint64(len(vs)))
			for _, v := range vs {
				writeStr(v)
			}
		}
	}
	writeNoiseMap(headerNoise)
	writeNoiseMap(bodyNoise)
	writeU64(uint64(len(urlNoise)))
	for _, u := range urlNoise {
		writeStr(u)
	}

	var key [32]byte
	h.Sum(key[:0])
	return key, c, true
}

func cloneMismatchReport(src *models.MockMismatchReport) *models.MockMismatchReport {
	if src == nil {
		return nil
	}
	cp := *src
	if len(src.Differs) > 0 {
		cp.Differs = append([]string(nil), src.Differs...)
	}
	if len(src.FieldDiffs) > 0 {
		cp.FieldDiffs = append([]models.MockFieldDiff(nil), src.FieldDiffs...)
	}
	if len(src.FieldReasons) > 0 {
		cp.FieldReasons = append([]models.FieldReason(nil), src.FieldReasons...)
	}
	if len(src.SkippedReads) > 0 {
		cp.SkippedReads = append([]string(nil), src.SkippedReads...)
	}
	return &cp
}

func (c *httpRefusalCache) lookup(key [32]byte) (*models.MockMismatchReport, bool) {
	c.mu.RLock()
	ent, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return cloneMismatchReport(&ent.report), true
}

func (c *httpRefusalCache) store(key [32]byte, report *models.MockMismatchReport) {
	if report == nil {
		return
	}
	cloned := cloneMismatchReport(report)
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[[32]byte]httpRefusalEntry, 32)
	} else if len(c.entries) >= httpRefusalCacheMaxEntries {
		clear(c.entries)
	}
	c.entries[key] = httpRefusalEntry{report: *cloned}
	c.mu.Unlock()
}
