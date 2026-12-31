package replayer

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

const (
	mysqlWriteUUIDRepeatMaxDistinct  = 65536
	mysqlWriteUUIDRepeatMaxVals      = 4096
	mysqlWriteUUIDRepeatMaxShapes    = 512
	mysqlWriteUUIDRepeatMaxJSONPaths = 256
)

type mysqlWriteUUIDRepeatSlot struct{}

type mysqlWriteUUIDRepeatStore struct {
	mu       sync.RWMutex
	armed    bool
	builtKey uint64
	hasGen   bool
	byShape  map[string]*mysqlWriteUUIDRepeatMeta
}

// mysqlWriteUUIDRepeatMeta records per-shape recording-driven UUID repetition
// and in-list UUID presence metadata computed once during the shape index build
// (keyed on RecordedSetGenOf so it shares ShapeBucketIndex's exact lifetime
// across test transitions). Bare-receipt writes refuse never-recorded UUIDs
// inside JSON lists (both states, even when non-repeating) and never-recorded
// UUIDs in repeating plain columns/fields in O(1), while continuing to confirm
// distinct per-call app-minted UUIDs.
type mysqlWriteUUIDRepeatMeta struct {
	recCount          int
	hasMarked         bool
	slotRepeats       []bool
	slotUnclear       []bool
	slotVals          []map[uint64]struct{}
	slotValsCapped    []bool
	slotSingletons    []map[uint64]struct{}
	slotMulti         []map[uint64]struct{}
	jsonKeyRepeats    map[string]bool
	jsonKeyVals       map[string]map[uint64]struct{}
	jsonKeySingletons map[string]map[uint64]struct{}
	jsonKeyMulti      map[string]map[uint64]struct{}
	jsonListVals      map[string]map[uint64]struct{}
	jsonListUnclear   map[string]bool
}

func (m *mysqlWriteUUIDRepeatMeta) hasAnyGuard() bool {
	if m == nil || m.hasMarked {
		return false
	}
	if len(m.jsonListVals) > 0 {
		return true
	}
	if m.recCount < 2 {
		return false
	}
	for _, r := range m.slotRepeats {
		if r {
			return true
		}
	}
	return len(m.jsonKeyRepeats) > 0
}

type mysqlWriteUUIDRepeatBuilder struct {
	recCount          int
	distinctWholeReqs int
	hasMarked         bool
	seenNames         map[string]struct{}
	wholeReqCounts    map[uint64]int
	slotCounts        []map[uint64]uint8
	slotRawDups       []map[uint64]struct{}
	slotRepeats       []bool
	slotUnclear       []bool
	slotVals          []map[uint64]struct{}
	slotValsCapped    []bool
	slotHasSingleton  []bool
	jsonCounts        map[string]map[uint64]uint8
	jsonRawDups       map[string]map[uint64]struct{}
	jsonRepeats       map[string]bool
	jsonUnclear       map[string]bool
	jsonVals          map[string]map[uint64]struct{}
	jsonListVals      map[string]map[uint64]struct{}
	jsonListUnclear   map[string]bool
}

func (b *mysqlWriteUUIDRepeatBuilder) MarkIncomplete() {
	b.hasMarked = true
	b.recCount++
}

func newMySQLWriteUUIDRepeatBuilder() *mysqlWriteUUIDRepeatBuilder {
	return &mysqlWriteUUIDRepeatBuilder{}
}

func mysqlWriteUUIDHash(val string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(val))))
	return h.Sum64()
}

func mysqlWriteWholeReqHash(slots []integrations.ShapeBucketSlot) uint64 {
	h := fnv.New64a()
	var sep [2]byte
	for _, sl := range slots {
		if sl.IsNullOrAbsent {
			sep[0] = 1
			sep[1] = 0
			_, _ = h.Write(sep[:])
			continue
		}
		sep[0] = 2
		sep[1] = byte(sl.Class)
		_, _ = h.Write(sep[:])
		_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(sl.Value))))
		_, _ = h.Write([]byte{0})
	}
	return h.Sum64()
}

func (b *mysqlWriteUUIDRepeatBuilder) ensureSlotLen(n int) {
	if n <= len(b.slotRepeats) {
		return
	}
	growBool := func(s []bool) []bool {
		out := make([]bool, n)
		copy(out, s)
		return out
	}
	growMap := func(s []map[uint64]struct{}) []map[uint64]struct{} {
		out := make([]map[uint64]struct{}, n)
		copy(out, s)
		return out
	}
	growCountMap := func(s []map[uint64]uint8) []map[uint64]uint8 {
		out := make([]map[uint64]uint8, n)
		copy(out, s)
		return out
	}
	b.slotCounts = growCountMap(b.slotCounts)
	b.slotRawDups = growMap(b.slotRawDups)
	b.slotRepeats = growBool(b.slotRepeats)
	b.slotUnclear = growBool(b.slotUnclear)
	b.slotVals = growMap(b.slotVals)
	b.slotValsCapped = growBool(b.slotValsCapped)
	b.slotHasSingleton = growBool(b.slotHasSingleton)
}

func (b *mysqlWriteUUIDRepeatBuilder) observeSlotUUID(p int, val string) {
	if p < 0 || val == "" {
		return
	}
	b.ensureSlotLen(p + 1)
	if b.slotUnclear[p] {
		return
	}
	h := mysqlWriteUUIDHash(val)
	if b.slotValsCapped[p] {
		return
	}
	cm := b.slotCounts[p]
	if cm == nil {
		cm = make(map[uint64]uint8, 16)
		b.slotCounts[p] = cm
	}
	prev := cm[h]
	if prev >= 2 {
		return
	}
	if prev == 1 {
		cm[h] = 2
		b.slotRepeats[p] = true
		if len(cm) > mysqlWriteUUIDRepeatMaxVals {
			for _, cnt := range cm {
				if cnt == 1 {
					b.slotHasSingleton[p] = true
					break
				}
			}
			b.slotValsCapped[p] = true
			b.slotCounts[p] = nil
		}
		return
	}
	if b.slotRepeats[p] {
		if len(cm) >= mysqlWriteUUIDRepeatMaxVals {
			b.slotHasSingleton[p] = true
			b.slotValsCapped[p] = true
			b.slotCounts[p] = nil
			return
		}
	} else if len(cm) >= mysqlWriteUUIDRepeatMaxDistinct {
		b.slotUnclear[p] = true
		b.slotCounts[p] = nil
		return
	}
	cm[h] = 1
}

type mysqlJSONUUIDLeaf struct {
	path   string
	val    string
	hash   uint64
	inList bool
}

func collectMySQLJSONUUIDLeaves(slotIdx int, raw string) []mysqlJSONUUIDLeaf {
	tr := strings.TrimSpace(raw)
	if len(tr) < 2 || (tr[0] != '{' && tr[0] != '[') {
		return nil
	}
	var root any
	if err := json.Unmarshal([]byte(tr), &root); err != nil {
		return nil
	}
	prefix := strconv.Itoa(slotIdx) + ":"
	var out []mysqlJSONUUIDLeaf
	var walk func(path string, v any, depth int, inList bool)
	walk = func(path string, v any, depth int, inList bool) {
		if depth > 16 {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				next := path + "." + k
				if path == prefix {
					next = prefix + k
				}
				walk(next, val, depth+1, inList)
			}
		case []any:
			next := path + "[]"
			for _, elem := range x {
				walk(next, elem, depth+1, true)
			}
		case string:
			if looksLikeMySQLUUID36(x) {
				out = append(out, mysqlJSONUUIDLeaf{
					path:   path,
					val:    x,
					hash:   mysqlWriteUUIDHash(x),
					inList: inList,
				})
			}
		}
	}
	walk(prefix, root, 0, false)
	return out
}

func (b *mysqlWriteUUIDRepeatBuilder) jsonPathCapReached(path string) bool {
	if _, ok := b.jsonListVals[path]; ok {
		return false
	}
	if _, ok := b.jsonCounts[path]; ok {
		return false
	}
	if _, ok := b.jsonRepeats[path]; ok {
		return false
	}
	total := len(b.jsonListVals) + len(b.jsonCounts) + len(b.jsonRepeats)
	if total >= mysqlWriteUUIDRepeatMaxJSONPaths {
		b.hasMarked = true
		b.jsonListVals = nil
		b.jsonListUnclear = nil
		b.jsonCounts = nil
		b.jsonRawDups = nil
		b.jsonRepeats = nil
		b.jsonUnclear = nil
		b.jsonVals = nil
		return true
	}
	return false
}

func (b *mysqlWriteUUIDRepeatBuilder) observeJSONListLeaf(path string, h uint64) {
	if b.hasMarked || b.jsonListUnclear[path] || b.jsonPathCapReached(path) {
		return
	}
	if b.jsonListVals == nil {
		b.jsonListVals = make(map[string]map[uint64]struct{}, 4)
	}
	vm := b.jsonListVals[path]
	if vm == nil {
		vm = make(map[uint64]struct{}, 16)
		b.jsonListVals[path] = vm
	}
	if _, ok := vm[h]; ok {
		return
	}
	if len(vm) >= mysqlWriteUUIDRepeatMaxDistinct {
		if b.jsonListUnclear == nil {
			b.jsonListUnclear = make(map[string]bool, 4)
		}
		b.jsonListUnclear[path] = true
		delete(b.jsonListVals, path)
		return
	}
	vm[h] = struct{}{}
}

func (b *mysqlWriteUUIDRepeatBuilder) observeJSONLeaf(path string, h uint64) {
	if b.hasMarked || b.jsonUnclear[path] || b.jsonPathCapReached(path) {
		return
	}
	if b.jsonCounts == nil {
		b.jsonCounts = make(map[string]map[uint64]uint8, 4)
	}
	cm := b.jsonCounts[path]
	if cm == nil {
		cm = make(map[uint64]uint8, 16)
		b.jsonCounts[path] = cm
	}
	prev := cm[h]
	if prev >= 2 {
		return
	}
	if prev == 1 {
		cm[h] = 2
		if b.jsonRepeats == nil {
			b.jsonRepeats = make(map[string]bool, 4)
		}
		b.jsonRepeats[path] = true
		if len(cm) > mysqlWriteUUIDRepeatMaxVals {
			if b.jsonUnclear == nil {
				b.jsonUnclear = make(map[string]bool, 4)
			}
			b.jsonUnclear[path] = true
			delete(b.jsonRepeats, path)
			delete(b.jsonCounts, path)
		}
		return
	}
	if b.jsonRepeats[path] {
		if len(cm) >= mysqlWriteUUIDRepeatMaxVals {
			if b.jsonUnclear == nil {
				b.jsonUnclear = make(map[string]bool, 4)
			}
			b.jsonUnclear[path] = true
			delete(b.jsonRepeats, path)
			delete(b.jsonCounts, path)
			return
		}
	} else if len(cm) >= mysqlWriteUUIDRepeatMaxDistinct {
		if b.jsonUnclear == nil {
			b.jsonUnclear = make(map[string]bool, 4)
		}
		b.jsonUnclear[path] = true
		delete(b.jsonCounts, path)
		return
	}
	cm[h] = 1
}

func mysqlWriteBaseSlotCount(slots []integrations.ShapeBucketSlot) int {
	totalCompound := 0
	for _, sl := range slots {
		if sl.IsNullOrAbsent {
			continue
		}
		tr := strings.TrimSpace(sl.Value)
		if !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
			totalCompound++
		}
	}
	base := len(slots) - 3*totalCompound
	if base < 0 {
		return len(slots)
	}
	return base
}

func (b *mysqlWriteUUIDRepeatBuilder) Observe(m *models.Mock, slots []integrations.ShapeBucketSlot) {
	if m == nil {
		return
	}
	// Deduplicate by recording name only (never pin *models.Mock pointers across
	// streamed disk loads) so one recording yielded from multiple tiers is never
	// counted twice.
	if m.Name != "" {
		if b.seenNames == nil {
			b.seenNames = make(map[string]struct{}, 16)
		}
		if _, dup := b.seenNames[m.Name]; dup {
			return
		}
		b.seenNames[m.Name] = struct{}{}
	}
	b.recCount++
	if b.hasMarked {
		return
	}
	if mysqlMockHasRequestMaskOrNoise(m) {
		if !mysqlMockAllowsPerSlotNoiseIndexing(m) {
			b.hasMarked = true
			return
		}
		// Modern explicit-Noise recording: mark any masked slot (or masked JSON
		// field) unclear so it is never refused, while keeping unmasked sibling
		// UUID columns (e.g. customer id beside a masked password_hash) guarded.
		pRed := placesOf(m)
		isQueryReq := len(m.Spec.MySQLRequests) > 0 && m.Spec.MySQLRequests[0].Header != nil && m.Spec.MySQLRequests[0].Header.Type == comQuery
		baseN := mysqlWriteBaseSlotCount(slots)
		for p := 0; p < baseN; p++ {
			if mysqlPlaceRedactsSlot(pRed, isQueryReq, p) || mysqlMockSlotMarkedNoiseWithVal(m, isQueryReq, p, slots[p].Value, slots[p].Value) {
				b.ensureSlotLen(p + 1)
				b.slotUnclear[p] = true
				tr := strings.TrimSpace(slots[p].Value)
				if !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
					nc := util.NewNoiseChecker(m.Noise)
					for _, lf := range collectMySQLJSONUUIDLeaves(p, tr) {
						if nc == nil || nc.IsNoisy(lf.val) || nc.IsNoisyWithin(lf.val) {
							if lf.inList {
								if b.jsonListUnclear == nil {
									b.jsonListUnclear = make(map[string]bool, 4)
								}
								b.jsonListUnclear[lf.path] = true
							} else {
								if b.jsonUnclear == nil {
									b.jsonUnclear = make(map[string]bool, 4)
								}
								b.jsonUnclear[lf.path] = true
							}
						}
					}
				}
			}
		}
	}
	// Deduplicate identical whole requests so exact duplicate retries beside a
	// majority of unique calls do not falsely flag a per-call ID column as
	// repeating. Still record slotRawRepeats / jsonRawRepeats so shapes whose
	// recordings are dominated by repeated single-column writes (e.g. one
	// startup UUID + 300 identical pause writes of one customer UUID) still
	// mark that slot repeating in Finalize.
	wholeH := mysqlWriteWholeReqHash(slots)
	if b.wholeReqCounts == nil {
		b.wholeReqCounts = make(map[uint64]int, 16)
	}
	prevWholeCount, dupWhole := b.wholeReqCounts[wholeH]
	if dupWhole {
		b.wholeReqCounts[wholeH] = prevWholeCount + 1
		baseN := mysqlWriteBaseSlotCount(slots)
		for p, sl := range slots {
			if sl.IsNullOrAbsent {
				continue
			}
			if sl.Class == integrations.ShapeBucketSlotUUID {
				b.ensureSlotLen(p + 1)
				if b.slotRawDups[p] == nil {
					b.slotRawDups[p] = make(map[uint64]struct{}, 4)
				}
				if len(b.slotRawDups[p]) < mysqlWriteUUIDRepeatMaxVals {
					b.slotRawDups[p][mysqlWriteUUIDHash(sl.Value)] = struct{}{}
				}
				continue
			}
			if p < baseN {
				tr := strings.TrimSpace(sl.Value)
				if !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
					for _, lf := range collectMySQLJSONUUIDLeaves(p, tr) {
						if !lf.inList {
							if b.jsonRawDups == nil {
								b.jsonRawDups = make(map[string]map[uint64]struct{}, 4)
							}
							if b.jsonRawDups[lf.path] == nil {
								b.jsonRawDups[lf.path] = make(map[uint64]struct{}, 4)
							}
							if len(b.jsonRawDups[lf.path]) < mysqlWriteUUIDRepeatMaxVals {
								b.jsonRawDups[lf.path][lf.hash] = struct{}{}
							}
						}
					}
				}
			}
		}
		return
	}
	if len(b.wholeReqCounts) < mysqlWriteUUIDRepeatMaxDistinct {
		b.wholeReqCounts[wholeH] = 1
	}
	b.distinctWholeReqs++

	baseN := mysqlWriteBaseSlotCount(slots)
	type recJSONDedupKey struct {
		path   string
		hash   uint64
		inList bool
	}
	var recJSONDedup map[recJSONDedupKey]struct{}
	for p, sl := range slots {
		if sl.IsNullOrAbsent {
			continue
		}
		if sl.Class == integrations.ShapeBucketSlotUUID {
			b.observeSlotUUID(p, sl.Value)
			continue
		}
		if p < baseN {
			tr := strings.TrimSpace(sl.Value)
			if !isAutoLearnRedactedPlaceholder(tr) && mysqlSlotValueIsListOrCompound(tr) {
				leaves := collectMySQLJSONUUIDLeaves(p, tr)
				if len(leaves) > 0 {
					if recJSONDedup == nil {
						recJSONDedup = make(map[recJSONDedupKey]struct{}, len(leaves))
					}
					for _, lf := range leaves {
						dk := recJSONDedupKey{path: lf.path, hash: lf.hash, inList: lf.inList}
						if _, seen := recJSONDedup[dk]; seen {
							continue
						}
						recJSONDedup[dk] = struct{}{}
						if lf.inList {
							b.observeJSONListLeaf(lf.path, lf.hash)
						} else {
							b.observeJSONLeaf(lf.path, lf.hash)
						}
					}
				}
			}
		}
	}
}

func (b *mysqlWriteUUIDRepeatBuilder) Finalize() *mysqlWriteUUIDRepeatMeta {
	return b.finalize(false)
}

func (b *mysqlWriteUUIDRepeatBuilder) FinalizeWholeSet() *mysqlWriteUUIDRepeatMeta {
	return b.finalize(true)
}

func (b *mysqlWriteUUIDRepeatBuilder) finalize(keepMulti bool) *mysqlWriteUUIDRepeatMeta {
	// If repeated whole-request recordings dominate over singleton whole
	// requests (e.g. 300 identical pause writes of one customer UUID alongside
	// a handful of startup/test writes), promote the raw duplicate hashes in
	// slotCounts/jsonCounts to count >= 2 while keeping exact retries beside a
	// majority of unique per-call IDs non-repeating.
	if b.recCount >= 2 && !b.hasMarked {
		repeatedWholeMocks := 0
		singletonWholeReqs := 0
		for _, c := range b.wholeReqCounts {
			if c >= 2 {
				repeatedWholeMocks += c
			} else if c == 1 {
				singletonWholeReqs++
			}
		}
		if repeatedWholeMocks >= singletonWholeReqs && repeatedWholeMocks >= 2 {
			for p, rawDups := range b.slotRawDups {
				if len(rawDups) == 0 || b.slotUnclear[p] || b.slotValsCapped[p] {
					continue
				}
				cm := b.slotCounts[p]
				if len(cm) == 0 {
					continue
				}
				for h := range rawDups {
					if _, ok := cm[h]; ok {
						cm[h] = 2
						b.slotRepeats[p] = true
					}
				}
				if b.slotRepeats[p] && len(cm) > mysqlWriteUUIDRepeatMaxVals {
					for _, cnt := range cm {
						if cnt == 1 {
							b.slotHasSingleton[p] = true
							break
						}
					}
					b.slotValsCapped[p] = true
					b.slotCounts[p] = nil
				}
			}
			for path, rawDups := range b.jsonRawDups {
				if len(rawDups) == 0 || b.jsonUnclear[path] {
					continue
				}
				cm := b.jsonCounts[path]
				if len(cm) == 0 {
					continue
				}
				for h := range rawDups {
					if _, ok := cm[h]; ok {
						cm[h] = 2
						if b.jsonRepeats == nil {
							b.jsonRepeats = make(map[string]bool, 4)
						}
						b.jsonRepeats[path] = true
					}
				}
				if b.jsonRepeats[path] && len(cm) > mysqlWriteUUIDRepeatMaxVals {
					if b.jsonUnclear == nil {
						b.jsonUnclear = make(map[string]bool, 4)
					}
					b.jsonUnclear[path] = true
					delete(b.jsonRepeats, path)
					delete(b.jsonCounts, path)
				}
			}
		}
	}

	// Per-start app-made rule on bare-receipt writes: a slot/key is app-made
	// when it carries at most one distinct value across all recordings OR every
	// observed value occurs at least twice (single boot ID, two pods, restart).
	// It is a repeating customer/reference only when at least one value repeats
	// (>=2) AND at least one value occurs exactly once (==1).
	var slotSingletons []map[uint64]struct{}
	var slotMulti []map[uint64]struct{}
	if keepMulti && len(b.slotCounts) > 0 {
		slotMulti = make([]map[uint64]struct{}, len(b.slotCounts))
	}
	for p, rep := range b.slotRepeats {
		if keepMulti && !b.slotUnclear[p] && !b.slotValsCapped[p] && p < len(b.slotCounts) {
			cm := b.slotCounts[p]
			var multi map[uint64]struct{}
			for h, cnt := range cm {
				if cnt >= 2 {
					if multi == nil {
						multi = make(map[uint64]struct{}, 4)
					}
					multi[h] = struct{}{}
				}
			}
			slotMulti[p] = multi
		}
		if !rep || b.slotUnclear[p] {
			b.slotRepeats[p] = false
			b.slotVals[p] = nil
			continue
		}
		if b.slotValsCapped[p] {
			b.slotRepeats[p] = false
			b.slotVals[p] = nil
			continue
		}
		cm := b.slotCounts[p]
		totalRecs, repeatedDistinct := 0, 0
		for _, cnt := range cm {
			totalRecs += int(cnt)
			if cnt >= 2 {
				repeatedDistinct++
			}
		}
		if dynamicval.ClassifyRepeatValueSummary(totalRecs, len(cm), repeatedDistinct, false) != dynamicval.RepeatValueCustomerRef {
			b.slotRepeats[p] = false
			b.slotVals[p] = nil
			continue
		}
		vs := make(map[uint64]struct{}, len(cm))
		var singles map[uint64]struct{}
		for h, cnt := range cm {
			vs[h] = struct{}{}
			if cnt == 1 {
				if singles == nil {
					singles = make(map[uint64]struct{}, 4)
				}
				singles[h] = struct{}{}
			}
		}
		b.slotVals[p] = vs
		if len(singles) > 0 {
			if slotSingletons == nil {
				slotSingletons = make([]map[uint64]struct{}, len(b.slotRepeats))
			}
			slotSingletons[p] = singles
		}
	}

	var jsonRepeats map[string]bool
	var jsonVals map[string]map[uint64]struct{}
	var jsonSingletons map[string]map[uint64]struct{}
	var jsonMulti map[string]map[uint64]struct{}
	if keepMulti && len(b.jsonCounts) > 0 {
		for k, cm := range b.jsonCounts {
			if b.jsonUnclear[k] {
				continue
			}
			var multi map[uint64]struct{}
			for h, cnt := range cm {
				if cnt >= 2 {
					if multi == nil {
						multi = make(map[uint64]struct{}, 4)
					}
					multi[h] = struct{}{}
				}
			}
			if len(multi) > 0 {
				if jsonMulti == nil {
					jsonMulti = make(map[string]map[uint64]struct{}, 4)
				}
				jsonMulti[k] = multi
			}
		}
	}
	if len(b.jsonRepeats) > 0 {
		jsonRepeats = make(map[string]bool, len(b.jsonRepeats))
		jsonVals = make(map[string]map[uint64]struct{}, len(b.jsonRepeats))
		for k := range b.jsonRepeats {
			if b.jsonUnclear[k] {
				continue
			}
			cm := b.jsonCounts[k]
			totalRecs, repeatedDistinct := 0, 0
			for _, cnt := range cm {
				totalRecs += int(cnt)
				if cnt >= 2 {
					repeatedDistinct++
				}
			}
			if dynamicval.ClassifyRepeatValueSummary(totalRecs, len(cm), repeatedDistinct, false) != dynamicval.RepeatValueCustomerRef {
				continue
			}
			vs := make(map[uint64]struct{}, len(cm))
			var singles map[uint64]struct{}
			for h, cnt := range cm {
				vs[h] = struct{}{}
				if cnt == 1 {
					if singles == nil {
						singles = make(map[uint64]struct{}, 4)
					}
					singles[h] = struct{}{}
				}
			}
			jsonRepeats[k] = true
			jsonVals[k] = vs
			if len(singles) > 0 {
				if jsonSingletons == nil {
					jsonSingletons = make(map[string]map[uint64]struct{}, len(b.jsonRepeats))
				}
				jsonSingletons[k] = singles
			}
		}
		if len(jsonRepeats) == 0 {
			jsonRepeats = nil
			jsonVals = nil
			jsonSingletons = nil
		}
	}

	// Free all temporary builder maps before retaining immutable metadata.
	b.seenNames = nil
	b.wholeReqCounts = nil
	b.slotCounts = nil
	b.slotRawDups = nil
	b.slotHasSingleton = nil
	b.jsonCounts = nil
	b.jsonRawDups = nil
	var jsonListVals map[string]map[uint64]struct{}
	var jsonListUnclear map[string]bool
	if len(b.jsonListVals) > 0 {
		jsonListVals = b.jsonListVals
	}
	if len(b.jsonListUnclear) > 0 {
		jsonListUnclear = b.jsonListUnclear
	}
	return &mysqlWriteUUIDRepeatMeta{
		recCount:          b.recCount,
		hasMarked:         b.hasMarked,
		slotRepeats:       b.slotRepeats,
		slotUnclear:       b.slotUnclear,
		slotVals:          b.slotVals,
		slotValsCapped:    b.slotValsCapped,
		slotSingletons:    slotSingletons,
		slotMulti:         slotMulti,
		jsonKeyRepeats:    jsonRepeats,
		jsonKeyVals:       jsonVals,
		jsonKeySingletons: jsonSingletons,
		jsonKeyMulti:      jsonMulti,
		jsonListVals:      jsonListVals,
		jsonListUnclear:   jsonListUnclear,
	}
}

func mysqlWriteUUIDRepeatCacheKey(mockDb integrations.MockMemDb) (rootDb integrations.MockMemDb, key uint64, hasGen bool, ok bool) {
	if mockDb == nil {
		return nil, 0, false, false
	}
	rootDb = unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	if gen, has := integrations.RecordedSetGenOf(rootDb); has && gen != 0 {
		return rootDb, gen, true, true
	}
	if k, has := mysqlKnownSetKey(rootDb); has && k != 0 {
		return rootDb, k, false, true
	}
	return rootDb, 0, false, false
}

func mysqlWriteUUIDRepeatMapKey(shapeKey, viewTag string) string {
	if viewTag == "" {
		return shapeKey
	}
	return shapeKey + "\x00" + viewTag
}

func storeMySQLWriteUUIDRepeatMeta(mockDb integrations.MockMemDb, shapeKey, viewTag string, meta *mysqlWriteUUIDRepeatMeta) {
	if mockDb == nil || shapeKey == "" || meta == nil {
		return
	}
	rootDb, curKey, hasGen, curOK := mysqlWriteUUIDRepeatCacheKey(mockDb)
	if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
		return
	}
	v, kept := integrations.Keep(rootDb, mysqlWriteUUIDRepeatSlot{}, func() any {
		return &mysqlWriteUUIDRepeatStore{}
	})
	if !kept {
		return
	}
	st, _ := v.(*mysqlWriteUUIDRepeatStore)
	if st == nil {
		return
	}
	mk := mysqlWriteUUIDRepeatMapKey(shapeKey, viewTag)
	st.mu.Lock()
	shouldArm := !hasGen && !st.armed
	if st.builtKey != curKey || st.hasGen != hasGen {
		st.byShape = nil
		st.builtKey = curKey
		st.hasGen = hasGen
	}
	if st.byShape == nil {
		st.byShape = make(map[string]*mysqlWriteUUIDRepeatMeta, 8)
	}
	if len(st.byShape) >= mysqlWriteUUIDRepeatMaxShapes {
		clear(st.byShape)
	}
	st.byShape[mk] = meta
	if shouldArm {
		st.armed = true
	}
	st.mu.Unlock()
	if shouldArm {
		integrations.WhenRestaged(rootDb, mysqlWriteUUIDRepeatSlot{}, func() {
			st.mu.Lock()
			if !st.hasGen {
				st.byShape = nil
				st.builtKey = 0
			}
			st.armed = false
			st.mu.Unlock()
		})
	}
}

func lookupMySQLWriteUUIDRepeatMeta(mockDb integrations.MockMemDb, shapeKey, viewTag string) *mysqlWriteUUIDRepeatMeta {
	if mockDb == nil || shapeKey == "" {
		return nil
	}
	rootDb, curKey, hasGen, curOK := mysqlWriteUUIDRepeatCacheKey(mockDb)
	if !curOK || curKey == 0 {
		return nil
	}
	v, kept := integrations.Keep(rootDb, mysqlWriteUUIDRepeatSlot{}, func() any {
		return &mysqlWriteUUIDRepeatStore{}
	})
	if !kept {
		return nil
	}
	st, _ := v.(*mysqlWriteUUIDRepeatStore)
	if st == nil {
		return nil
	}
	mk := mysqlWriteUUIDRepeatMapKey(shapeKey, viewTag)
	st.mu.RLock()
	var out *mysqlWriteUUIDRepeatMeta
	if st.builtKey == curKey && st.hasGen == hasGen && st.byShape != nil {
		out = st.byShape[mk]
	}
	st.mu.RUnlock()
	return out
}

func buildMySQLWriteUUIDRepeatMetaLocal(
	cands []*models.Mock,
	scope mysqlShapeBucketScope,
) *mysqlWriteUUIDRepeatMeta {
	wrb := newMySQLWriteUUIDRepeatBuilder()
	for _, cm := range cands {
		if cm == nil {
			continue
		}
		ex := extractMySQLShapeBucketRec(cm, scope)
		if ex.Undecided || len(ex.Slots) == 0 {
			wrb.MarkIncomplete()
		} else {
			wrb.Observe(cm, ex.Slots)
		}
	}
	if wrb.recCount < 1 {
		return nil
	}
	return wrb.Finalize()
}

// getOrBuildMySQLWriteUUIDRepeatMetaAll returns the recording-driven UUID
// repeat summary computed across all recordings of the write shape in the set
// (including per-test recordings). Used only to loosen local repeat-guard
// refusals (e.g. a UUID recorded in another pause, split jobs across a pause
// and a test, or an incomplete/capped/marked whole-set summary). Cached once
// per (set generation, shapeKey) via storeMySQLWriteUUIDRepeatMeta; never
// caches aborted/cancelled/errored scans.
func getOrBuildMySQLWriteUUIDRepeatMetaAll(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	decodeCtx *wire.DecodeContext,
	sbShapeKey string,
	scope mysqlShapeBucketScope,
) (*mysqlWriteUUIDRepeatMeta, bool) {
	if mockDb == nil || sbShapeKey == "" {
		return nil, false
	}
	const allTag = "all|shape"
	if cached := lookupMySQLWriteUUIDRepeatMeta(mockDb, sbShapeKey, allTag); cached != nil {
		return cached, false
	}
	rootDb := unwrapMySQLRootMockDb(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	wrb := newMySQLWriteUUIDRepeatBuilder()
	usedIdx := false
	aborted := false
	if shapeKeys := mysqlShapeRecordedSetKeys(req, liveSQL, decodeCtx); len(shapeKeys) > 0 {
		seen := make(map[string]struct{}, 32)
		uIdx, rErr := integrations.RangeAllRecordedSetByKeys(rootDb, models.MySQL, shapeKeys, func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				aborted = true
				return false
			}
			if name != "" {
				if _, dup := seen[name]; dup {
					return true
				}
				seen[name] = struct{}{}
			}
			m, lErr := load()
			if lErr != nil {
				aborted = true
				return false
			}
			if m == nil || m.Kind != models.MySQL {
				return true
			}
			if mkShape, okShape := mysqlShapeBucketKeyForRec(m, false); !okShape || mkShape != sbShapeKey {
				return true
			}
			ex := extractMySQLShapeBucketRec(m, scope)
			if ex.Undecided || len(ex.Slots) == 0 {
				wrb.MarkIncomplete()
			} else {
				wrb.Observe(m, ex.Slots)
			}
			return true
		})
		if rErr != nil || (ctx != nil && ctx.Err() != nil) {
			aborted = true
		}
		usedIdx = uIdx
	}
	if aborted {
		return nil, true
	}
	if !usedIdx || wrb.recCount < 1 {
		return nil, false
	}
	meta := wrb.FinalizeWholeSet()
	storeMySQLWriteUUIDRepeatMeta(mockDb, sbShapeKey, allTag, meta)
	return meta, false
}

// mysqlWriteUUIDRepeatLocalAndWholeRefuse checks the local candidate repeat
// guard first and lets the whole-set scan (tests included) ONLY loosen local
// false singletons: if every UUID that occurred once in the local pause has a
// second occurrence anywhere in the whole set (another pause or inside a test),
// that slot or JSON key does not refuse. Recordings owned by tests never cause
// a pause write to refuse (because the local check runs first).
func mysqlWriteUUIDRepeatLocalAndWholeRefuse(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	decodeCtx *wire.DecodeContext,
	sbShapeKey string,
	scope mysqlShapeBucketScope,
	localCands []*models.Mock,
	liveSlots []integrations.ShapeBucketSlot,
) bool {
	localMeta := buildMySQLWriteUUIDRepeatMetaLocal(localCands, scope)
	return mysqlWriteUUIDRepeatRefusesWithWholeLoosen(
		ctx, mockDb, req, liveSQL, decodeCtx, sbShapeKey, scope,
		localMeta, nil, liveSlots, integrations.ShapeBucketQueryOpts{},
	)
}

func mysqlWriteUUIDRepeatRefusesWithWholeLoosen(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	req mysql.Request,
	liveSQL string,
	decodeCtx *wire.DecodeContext,
	sbShapeKey string,
	scope mysqlShapeBucketScope,
	localMeta *mysqlWriteUUIDRepeatMeta,
	idx *integrations.ShapeBucketIndex,
	liveSlots []integrations.ShapeBucketSlot,
	qOpts integrations.ShapeBucketQueryOpts,
) bool {
	if !mysqlWriteUUIDRepeatRefusesSlots(localMeta, idx, liveSlots, qOpts) {
		return false
	}
	wholeMeta, aborted := getOrBuildMySQLWriteUUIDRepeatMetaAll(ctx, mockDb, req, liveSQL, decodeCtx, sbShapeKey, scope)
	if aborted {
		return false
	}
	if wholeMeta == nil {
		return true
	}
	// A UUID recorded anywhere in the whole set is never "new", and an
	// incomplete/capped/marked whole-set summary never refuses.
	if !mysqlWriteUUIDRepeatRefusesSlots(wholeMeta, nil, liveSlots, integrations.ShapeBucketQueryOpts{}) {
		return false
	}
	allSingletonsMulti := func(singles, multi map[uint64]struct{}) bool {
		if len(singles) == 0 || len(multi) == 0 {
			return false
		}
		for h := range singles {
			if _, ok := multi[h]; !ok {
				return false
			}
		}
		return true
	}
	wholeSlotRefuses := func(p int, liveVal string) bool {
		if wholeMeta.hasMarked || wholeMeta.recCount < 2 {
			return false
		}
		if p >= len(wholeMeta.slotRepeats) || !wholeMeta.slotRepeats[p] {
			return false
		}
		if p < len(wholeMeta.slotUnclear) && wholeMeta.slotUnclear[p] {
			return false
		}
		if p < len(wholeMeta.slotValsCapped) && wholeMeta.slotValsCapped[p] {
			return false
		}
		if p >= len(wholeMeta.slotVals) || len(wholeMeta.slotVals[p]) < 2 {
			return false
		}
		if _, ok := wholeMeta.slotVals[p][mysqlWriteUUIDHash(liveVal)]; ok {
			return false
		}
		return true
	}
	if localMeta.recCount >= 2 {
		hasSlotRepeat := false
		for p, rep := range localMeta.slotRepeats {
			if !rep || p >= len(liveSlots) || liveSlots[p].IsNullOrAbsent {
				continue
			}
			if liveSlots[p].Class == integrations.ShapeBucketSlotUUID || looksLikeMySQLUUID36(liveSlots[p].Value) {
				hasSlotRepeat = true
				if p < len(localMeta.slotVals) && !localMeta.slotValsCapped[p] && len(localMeta.slotVals[p]) >= 2 {
					if _, ok := localMeta.slotVals[p][mysqlWriteUUIDHash(liveSlots[p].Value)]; !ok {
						if !wholeSlotRefuses(p, liveSlots[p].Value) {
							continue
						}
						var singles, multi map[uint64]struct{}
						if p < len(localMeta.slotSingletons) {
							singles = localMeta.slotSingletons[p]
						}
						if p < len(wholeMeta.slotMulti) {
							multi = wholeMeta.slotMulti[p]
						}
						if !allSingletonsMulti(singles, multi) {
							return true
						}
					}
				}
			}
		}
		if hasSlotRepeat && idx != nil {
			if pres := idx.ProbeSlotValuePresence(liveSlots, qOpts); pres.Usable {
				for p, st := range pres.States {
					if st == integrations.ShapeBucketSlotPresenceAbsent &&
						p < len(localMeta.slotRepeats) && localMeta.slotRepeats[p] &&
						p < len(liveSlots) && !liveSlots[p].IsNullOrAbsent {
						if !wholeSlotRefuses(p, liveSlots[p].Value) {
							continue
						}
						var singles, multi map[uint64]struct{}
						if p < len(localMeta.slotSingletons) {
							singles = localMeta.slotSingletons[p]
						}
						if p < len(wholeMeta.slotMulti) {
							multi = wholeMeta.slotMulti[p]
						}
						if !allSingletonsMulti(singles, multi) {
							return true
						}
					}
				}
			}
		}
	}
	if len(localMeta.jsonListVals) > 0 || (localMeta.recCount >= 2 && len(localMeta.jsonKeyRepeats) > 0) {
		baseN := mysqlWriteBaseSlotCount(liveSlots)
		for p := 0; p < baseN && p < len(liveSlots); p++ {
			if liveSlots[p].IsNullOrAbsent {
				continue
			}
			tr := strings.TrimSpace(liveSlots[p].Value)
			if isAutoLearnRedactedPlaceholder(tr) || !mysqlSlotValueIsListOrCompound(tr) {
				continue
			}
			for _, lf := range collectMySQLJSONUUIDLeaves(p, tr) {
				if lf.inList {
					if localMeta.jsonListUnclear[lf.path] || wholeMeta.hasMarked || wholeMeta.jsonListUnclear[lf.path] {
						continue
					}
					if vals := localMeta.jsonListVals[lf.path]; len(vals) > 0 {
						if _, ok := vals[lf.hash]; !ok {
							wVals := wholeMeta.jsonListVals[lf.path]
							if len(wVals) == 0 {
								continue
							}
							if _, knownInWhole := wVals[lf.hash]; !knownInWhole {
								return true
							}
						}
					}
					continue
				}
				if localMeta.recCount < 2 || !localMeta.jsonKeyRepeats[lf.path] {
					continue
				}
				if wholeMeta.hasMarked || wholeMeta.recCount < 2 || !wholeMeta.jsonKeyRepeats[lf.path] {
					continue
				}
				if vals := localMeta.jsonKeyVals[lf.path]; len(vals) >= 2 {
					if _, ok := vals[lf.hash]; !ok {
						wVals := wholeMeta.jsonKeyVals[lf.path]
						if len(wVals) < 2 {
							continue
						}
						if _, knownInWhole := wVals[lf.hash]; knownInWhole {
							continue
						}
						if !allSingletonsMulti(localMeta.jsonKeySingletons[lf.path], wholeMeta.jsonKeyMulti[lf.path]) {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func mysqlWriteUUIDRepeatRefusesSlots(
	meta *mysqlWriteUUIDRepeatMeta,
	idx *integrations.ShapeBucketIndex,
	liveSlots []integrations.ShapeBucketSlot,
	qOpts integrations.ShapeBucketQueryOpts,
) bool {
	if !meta.hasAnyGuard() {
		return false
	}
	if meta.recCount >= 2 {
		hasSlotRepeat := false
		for p, rep := range meta.slotRepeats {
			if !rep || p >= len(liveSlots) || liveSlots[p].IsNullOrAbsent {
				continue
			}
			if liveSlots[p].Class == integrations.ShapeBucketSlotUUID || looksLikeMySQLUUID36(liveSlots[p].Value) {
				hasSlotRepeat = true
				if p < len(meta.slotVals) && !meta.slotValsCapped[p] && len(meta.slotVals[p]) >= 2 {
					if _, ok := meta.slotVals[p][mysqlWriteUUIDHash(liveSlots[p].Value)]; !ok {
						return true
					}
				}
			}
		}
		if hasSlotRepeat && idx != nil {
			if pres := idx.ProbeSlotValuePresence(liveSlots, qOpts); pres.Usable {
				for p, st := range pres.States {
					if st == integrations.ShapeBucketSlotPresenceAbsent &&
						p < len(meta.slotRepeats) && meta.slotRepeats[p] &&
						p < len(liveSlots) && !liveSlots[p].IsNullOrAbsent {
						return true
					}
				}
			}
		}
	}
	if len(meta.jsonListVals) > 0 || (meta.recCount >= 2 && len(meta.jsonKeyRepeats) > 0) {
		baseN := mysqlWriteBaseSlotCount(liveSlots)
		for p := 0; p < baseN && p < len(liveSlots); p++ {
			if liveSlots[p].IsNullOrAbsent {
				continue
			}
			tr := strings.TrimSpace(liveSlots[p].Value)
			if isAutoLearnRedactedPlaceholder(tr) || !mysqlSlotValueIsListOrCompound(tr) {
				continue
			}
			for _, lf := range collectMySQLJSONUUIDLeaves(p, tr) {
				if lf.inList {
					if meta.jsonListUnclear[lf.path] {
						continue
					}
					if vals := meta.jsonListVals[lf.path]; len(vals) > 0 {
						if _, ok := vals[lf.hash]; !ok {
							return true
						}
					}
					continue
				}
				if meta.recCount < 2 || !meta.jsonKeyRepeats[lf.path] {
					continue
				}
				if vals := meta.jsonKeyVals[lf.path]; len(vals) >= 2 {
					if _, ok := vals[lf.hash]; !ok {
						return true
					}
				}
			}
		}
	}
	return false
}

// MySQLWriteUUIDRepeatSlotSummaryForTest exercises the recording-driven UUID
// repeat tracker directly on a slice of values (including >65,536 distinct
// values) and returns (recCount, repeats, unclear).
func MySQLWriteUUIDRepeatSlotSummaryForTest(values []string) (recCount int, repeats bool, unclear bool) {
	b := newMySQLWriteUUIDRepeatBuilder()
	for _, v := range values {
		b.recCount++
		b.observeSlotUUID(0, v)
	}
	meta := b.Finalize()
	if len(meta.slotRepeats) > 0 {
		repeats = meta.slotRepeats[0]
	}
	if len(meta.slotUnclear) > 0 {
		unclear = meta.slotUnclear[0]
	}
	return meta.recCount, repeats, unclear
}
