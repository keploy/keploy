package integrations

import (
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

type dbUserProofSlot struct{}
type dbUserProofGenKey struct {
	src uint8
	gen uint64
}
type dbUserProofFlightKey struct {
	kind models.Kind
	key  dbUserProofGenKey
}
type dbUserProofEntry struct {
	key   dbUserProofGenKey
	built bool
	proof *models.DBUserViewProof
}
type dbUserProofFlight struct {
	done  chan struct{}
	proof *models.DBUserViewProof
}
type dbUserProofCache struct {
	mu       sync.Mutex
	entries  map[models.Kind]*dbUserProofEntry
	inFlight map[dbUserProofFlightKey]*dbUserProofFlight
}

func dbUserProofKey(db MockMemDb) (dbUserProofGenKey, bool) {
	if gen, ok := RecordedSetGenOf(db); ok && gen != 0 {
		return dbUserProofGenKey{1, gen}, true
	}
	if ep, ok := StagingEpochOf(db); ok {
		return dbUserProofGenKey{2, ep}, true
	}
	return dbUserProofGenKey{}, false
}

func (c *dbUserProofCache) invalidate(target MockMemDb) bool {
	cur, ok := dbUserProofKey(target)
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := false
	for _, e := range c.entries {
		if !e.built {
			continue
		}
		if !ok || cur.gen == 0 || !KeptGeneration(cur.gen) || cur != e.key {
			if ok && cur.src != e.key.src {
				e.key = dbUserProofGenKey{}
			}
			e.built, e.proof = false, nil
		} else {
			kept = true
		}
	}
	return !kept
}

func (c *dbUserProofCache) arm(root MockMemDb) {
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(root, dbUserProofSlot{}, func() {
		if !c.invalidate(root) && !inArm.Load() {
			c.arm(root)
		}
	})
	inArm.Store(false)
	c.invalidate(root)
}

func incompleteProof(kind models.Kind) *models.DBUserViewProof {
	b := models.NewDBUserViewProofBuilder(kind)
	b.MarkIncomplete()
	return b.Finalize()
}

func buildProofFromStore(db MockMemDb, kind models.Kind, fallbackPools ...[]*models.Mock) (*models.DBUserViewProof, bool) {
	for _, target := range []MockMemDb{db, unwrapRootMockMemDb(db)} {
		if target == nil {
			continue
		}
		if kindR, ok := target.(RecordedSetRanger); ok {
			b := models.NewDBUserViewProofBuilder(kind)
			visited := 0
			whole, err := kindR.RangeRecordedSet(kind, func(_ string, load func() (*models.Mock, error)) bool {
				visited++
				mk, lerr := load()
				if lerr != nil {
					b.MarkIncomplete()
					return false
				}
				if mk != nil {
					b.Add(mk)
				}
				return !b.Incomplete()
			})
			if err != nil {
				b.MarkIncomplete()
				return b.Finalize(), true
			}
			if whole {
				return b.Finalize(), true
			}
			if visited > 0 {
				b.MarkIncomplete()
				return b.Finalize(), true
			}
		}
		if allR, ok := target.(AllRecordedSetRanger); ok {
			b := models.NewDBUserViewProofBuilder(kind)
			visited := 0
			whole, err := allR.RangeAllRecordedSet(func(_ string, load func() (*models.Mock, error)) bool {
				visited++
				mk, lerr := load()
				if lerr != nil {
					b.MarkIncomplete()
					return false
				}
				if mk != nil && mk.Kind == kind {
					b.Add(mk)
				}
				return !b.Incomplete()
			})
			if err != nil {
				b.MarkIncomplete()
				return b.Finalize(), true
			}
			if whole {
				return b.Finalize(), true
			}
			if visited > 0 {
				b.MarkIncomplete()
				return b.Finalize(), true
			}
		}
	}
	b := models.NewDBUserViewProofBuilder(kind)
	seen := map[*models.Mock]struct{}{}
	add := func(mk *models.Mock) {
		if mk != nil {
			if _, dup := seen[mk]; !dup {
				seen[mk] = struct{}{}
				b.Add(mk)
			}
		}
	}
	for _, pool := range fallbackPools {
		for _, mk := range pool {
			add(mk)
		}
	}
	for _, src := range []MockMemDb{db, unwrapRootMockMemDb(db)} {
		if src != nil {
			if consumed, ok := ConsumedInCallView(src); ok {
				for _, mk := range consumed {
					add(mk)
				}
			}
		}
	}
	return b.Finalize(), false
}

// DBUserViewProofFor returns the per-set DBUserViewProof for kind, cached once
// per staged set over RecordedSetRanger (single kind, no second decode).
func DBUserViewProofFor(db MockMemDb, kind models.Kind, fallbackPools ...[]*models.Mock) *models.DBUserViewProof {
	root := unwrapRootMockMemDb(db)
	key, hasKey := dbUserProofKey(db)
	if hasKey && !KeptGeneration(key.gen) {
		return incompleteProof(kind)
	}
	var cache *dbUserProofCache
	if root != nil {
		if v, ok := Keep(root, dbUserProofSlot{}, func() any { return &dbUserProofCache{} }); ok {
			cache, _ = v.(*dbUserProofCache)
		}
	}
	useCache := cache != nil && hasKey && key.gen != 0
	if !useCache {
		p, _ := buildProofFromStore(db, kind, fallbackPools...)
		if hasKey {
			if ka, oka := dbUserProofKey(db); !oka || ka != key || !KeptGeneration(ka.gen) {
				return incompleteProof(kind)
			}
		}
		return p
	}
	if db != root {
		if rk, rok := dbUserProofKey(root); rok && rk == key {
			cache.mu.Lock()
			if e := cache.entries[kind]; e != nil && e.built && e.key == key {
				p := e.proof
				cache.mu.Unlock()
				return p
			}
			cache.mu.Unlock()
		}
		p, fromStore := buildProofFromStore(db, kind, fallbackPools...)
		if ka, oka := dbUserProofKey(db); !oka || ka != key || !KeptGeneration(ka.gen) {
			return incompleteProof(kind)
		}
		if fromStore && !p.Incomplete() {
			if rk, rok := dbUserProofKey(root); rok && rk == key {
				cache.mu.Lock()
				if cache.entries == nil {
					cache.entries = map[models.Kind]*dbUserProofEntry{}
				}
				e := cache.entries[kind]
				if e == nil {
					e = &dbUserProofEntry{}
					cache.entries[kind] = e
				}
				stored := e.key.src != key.src || key.gen >= e.key.gen
				if stored {
					e.key, e.built, e.proof = key, true, p
				}
				cache.mu.Unlock()
				if stored {
					cache.arm(root)
				}
			}
		}
		return p
	}
	fk := dbUserProofFlightKey{kind, key}
	for {
		cache.mu.Lock()
		if e := cache.entries[kind]; e != nil && e.built && e.key == key {
			p := e.proof
			cache.mu.Unlock()
			return p
		}
		if fl := cache.inFlight[fk]; fl != nil {
			cache.mu.Unlock()
			<-fl.done
			if fl.proof != nil {
				return fl.proof
			}
			continue
		}
		fl := &dbUserProofFlight{done: make(chan struct{})}
		if cache.inFlight == nil {
			cache.inFlight = map[dbUserProofFlightKey]*dbUserProofFlight{}
		}
		cache.inFlight[fk] = fl
		cache.mu.Unlock()

		var p *models.DBUserViewProof
		func() {
			defer func() {
				cache.mu.Lock()
				fl.proof = p
				delete(cache.inFlight, fk)
				close(fl.done)
				cache.mu.Unlock()
			}()
			built, fromStore := buildProofFromStore(db, kind, fallbackPools...)
			if ka, oka := dbUserProofKey(db); !oka || ka != key || !KeptGeneration(ka.gen) {
				p = incompleteProof(kind)
				return
			}
			p = built
			if fromStore {
				cache.mu.Lock()
				if cache.entries == nil {
					cache.entries = map[models.Kind]*dbUserProofEntry{}
				}
				e := cache.entries[kind]
				if e == nil {
					e = &dbUserProofEntry{}
					cache.entries[kind] = e
				}
				stored := e.key.src != key.src || key.gen >= e.key.gen
				if stored {
					e.key, e.built, e.proof = key, true, p
				}
				cache.mu.Unlock()
				if stored {
					cache.arm(root)
				}
			}
		}()
		return p
	}
}
