package replayer

import (
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

const maxMySQLInTestRefusalEntries = 2048

type mysqlInTestRefusalSlot struct{}

type mysqlInTestRevisionReader interface {
	Revision() uint64
	RevisionByKind(models.Kind) uint64
}

type mysqlInTestViewKey struct {
	testName    string
	roundEpoch  uint64
	roundBounds uint64
}

type mysqlInTestRefusalKey struct {
	testName    string
	roundEpoch  uint64
	roundGen    uint64
	roundBounds uint64
	hasRound    bool
	rev         uint64
	kindRev     uint64
	sharedView  uint64
	sharedStore uint64
	stagingGen  uint64
	setKey      uint64
	stateEpoch  uint64
	noiseStrict bool
	inTx        bool
	dbUnknown   bool
	userUnknown bool
	cmdKey      [32]byte
	liveDB      string
	liveUser    string
	boundName   string
}

type mysqlInTestRefusalCache struct {
	stateEpoch atomic.Uint64
	hits       atomic.Int64

	mu         sync.Mutex
	armed      bool
	total      int
	byView     map[mysqlInTestViewKey]map[mysqlInTestRefusalKey]*mockMiss
	viewHooked map[mysqlInTestViewKey]bool
	endedViews map[mysqlInTestViewKey]bool
}

func (c *mysqlInTestRefusalCache) dropView(vk mysqlInTestViewKey) {
	if c == nil {
		return
	}
	c.stateEpoch.Add(1)
	c.mu.Lock()
	if m, ok := c.byView[vk]; ok {
		c.total -= len(m)
		if c.total < 0 {
			c.total = 0
		}
		delete(c.byView, vk)
	}
	delete(c.viewHooked, vk)
	if len(c.endedViews) >= maxMySQLInTestRefusalEntries {
		clear(c.endedViews)
	}
	if c.endedViews == nil {
		c.endedViews = make(map[mysqlInTestViewKey]bool, 8)
	}
	c.endedViews[vk] = true
	c.mu.Unlock()
}

func (c *mysqlInTestRefusalCache) dropAll() {
	if c == nil {
		return
	}
	c.stateEpoch.Add(1)
	c.mu.Lock()
	c.armed = false
	c.total = 0
	c.byView = nil
	c.viewHooked = nil
	c.endedViews = nil
	c.mu.Unlock()
}

func getMySQLInTestRefusalCache(db integrations.MockMemDb) *mysqlInTestRefusalCache {
	if db == nil {
		return nil
	}
	root := unwrapMySQLRootMockDb(db)
	if root == nil {
		root = db
	}
	v, ok := integrations.Keep(root, mysqlInTestRefusalSlot{}, func() any {
		return &mysqlInTestRefusalCache{}
	})
	if !ok {
		return nil
	}
	c, _ := v.(*mysqlInTestRefusalCache)
	return c
}

func bumpMySQLInTestRefusalEpoch(db integrations.MockMemDb) {
	if c := getMySQLInTestRefusalCache(db); c != nil {
		c.stateEpoch.Add(1)
	}
}

func cloneMySQLMockMiss(m *mockMiss) *mockMiss {
	if m == nil {
		return nil
	}
	cp := *m
	if len(m.fieldDiffs) > 0 {
		cp.fieldDiffs = make([]models.MockFieldDiff, len(m.fieldDiffs))
		copy(cp.fieldDiffs, m.fieldDiffs)
	}
	return &cp
}

func buildMySQLInTestRefusalKey(
	db integrations.MockMemDb,
	call integrations.CallRound,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	noiseStrict bool,
) (mysqlInTestRefusalKey, mysqlInTestViewKey, bool) {
	if db == nil || req.Header == nil || !call.Read() {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	testName := call.Test()
	if testName == "" {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	if req.Header.Type != comQuery && req.Header.Type != comStmtExecute {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	rr, hasRR := db.(mysqlInTestRevisionReader)
	if !hasRR {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	rev := rr.Revision()
	kindRev := rr.RevisionByKind(models.MySQL)
	if rev == 0 || kindRev == 0 || !integrations.KeptGeneration(rev) || !integrations.KeptGeneration(kindRev) {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	sharedGen, hasShared := integrations.SharedGenerationOf(db, models.MySQL)
	if !hasShared || (sharedGen.View == 0 && sharedGen.Store == 0) ||
		(sharedGen.Store != 0 && !integrations.KeptGeneration(sharedGen.Store)) {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	stagingGen, hasStaging := integrations.StagingGenerationOf(db, models.MySQL)
	if !hasStaging || stagingGen == 0 || !integrations.KeptGeneration(stagingGen) {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	setKey, hasSet := mysqlKnownSetKey(db)
	if !hasSet || setKey == 0 || !integrations.KeptGeneration(setKey) {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	liveDB, liveUser := mysqlLiveDBAndUser(decodeCtx)
	cmdKey, ok := mysqlCommandKey(req, decodeCtx, liveDB, liveUser)
	if !ok {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	var inTx, dbUnknown, userUnknown bool
	var boundName string
	if decodeCtx != nil {
		inTx = decodeCtx.InTx
		dbUnknown = decodeCtx.DatabaseUnknown
		userUnknown = decodeCtx.UsernameUnknown
		if decodeCtx.Bound != nil {
			boundName = decodeCtx.Bound.Name
		}
	}
	c := getMySQLInTestRefusalCache(db)
	if c == nil {
		return mysqlInTestRefusalKey{}, mysqlInTestViewKey{}, false
	}
	roundAt, hasRound := call.Round()
	vk := mysqlInTestViewKey{
		testName:    testName,
		roundEpoch:  roundAt.Epoch,
		roundBounds: roundAt.Bounds,
	}
	return mysqlInTestRefusalKey{
		testName:    testName,
		roundEpoch:  roundAt.Epoch,
		roundGen:    roundAt.Gen,
		roundBounds: roundAt.Bounds,
		hasRound:    hasRound,
		rev:         rev,
		kindRev:     kindRev,
		sharedView:  sharedGen.View,
		sharedStore: sharedGen.Store,
		stagingGen:  stagingGen,
		setKey:      setKey,
		stateEpoch:  c.stateEpoch.Load(),
		noiseStrict: noiseStrict,
		inTx:        inTx,
		dbUnknown:   dbUnknown,
		userUnknown: userUnknown,
		cmdKey:      cmdKey,
		liveDB:      strings.ToLower(strings.TrimSpace(liveDB)),
		liveUser:    liveUser,
		boundName:   boundName,
	}, vk, true
}

func lookupMySQLInTestRefusal(
	db integrations.MockMemDb,
	k mysqlInTestRefusalKey,
	vk mysqlInTestViewKey,
) (*mockMiss, bool) {
	c := getMySQLInTestRefusalCache(db)
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	var m *mockMiss
	var hit bool
	if vm := c.byView[vk]; vm != nil {
		m, hit = vm[k]
	}
	c.mu.Unlock()
	if !hit {
		return nil, false
	}
	c.hits.Add(1)
	return cloneMySQLMockMiss(m), true
}

func storeMySQLInTestRefusal(
	db integrations.MockMemDb,
	call integrations.CallRound,
	req mysql.Request,
	decodeCtx *wire.DecodeContext,
	noiseStrict bool,
	pinnedKey mysqlInTestRefusalKey,
	pinnedView mysqlInTestViewKey,
	miss *mockMiss,
) {
	// Verify no recording, view, release, or command state moved while
	// matchCommandWith was running (prevents stale concurrent refusal caching).
	afterKey, afterView, afterOK := buildMySQLInTestRefusalKey(db, call, req, decodeCtx, noiseStrict)
	if !afterOK || afterKey != pinnedKey || afterView != pinnedView {
		return
	}
	c := getMySQLInTestRefusalCache(db)
	if c == nil {
		return
	}
	stored := cloneMySQLMockMiss(miss)

	shouldArmRestage := false
	shouldHookView := false
	c.mu.Lock()
	if c.endedViews[pinnedView] {
		c.mu.Unlock()
		return
	}
	if !c.viewHooked[pinnedView] {
		if c.viewHooked == nil {
			c.viewHooked = make(map[mysqlInTestViewKey]bool, 4)
		}
		c.viewHooked[pinnedView] = true
		shouldHookView = true
	}
	if !c.armed {
		c.armed = true
		shouldArmRestage = true
	}
	c.mu.Unlock()

	// Register ViewEnd and WhenRestaged callbacks outside c.mu to avoid any
	// lock-ordering inversion with the store.
	if shouldHookView {
		if ve, ok := db.(integrations.ViewEnd); ok {
			if !ve.AtViewEnd(func() { c.dropView(pinnedView) }) {
				c.dropView(pinnedView)
				return
			}
		}
	}
	if shouldArmRestage {
		root := unwrapMySQLRootMockDb(db)
		if root == nil {
			root = db
		}
		integrations.WhenRestaged(root, mysqlInTestRefusalSlot{}, c.dropAll)
	}

	// Re-check key after hook registration (view may have ended concurrently).
	reKey, reView, reOK := buildMySQLInTestRefusalKey(db, call, req, decodeCtx, noiseStrict)
	if !reOK || reKey != pinnedKey || reView != pinnedView {
		return
	}

	c.mu.Lock()
	if c.endedViews[pinnedView] {
		c.mu.Unlock()
		return
	}
	if c.total >= maxMySQLInTestRefusalEntries {
		c.total = 0
		c.byView = nil
	}
	if c.byView == nil {
		c.byView = make(map[mysqlInTestViewKey]map[mysqlInTestRefusalKey]*mockMiss, 4)
	}
	vm := c.byView[pinnedView]
	if vm == nil {
		vm = make(map[mysqlInTestRefusalKey]*mockMiss, 16)
		c.byView[pinnedView] = vm
	}
	if _, exists := vm[pinnedKey]; !exists {
		c.total++
	}
	vm[pinnedKey] = stored
	c.mu.Unlock()
}
