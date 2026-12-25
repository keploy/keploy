package integrations

import (
	"encoding/base64"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

// DateOriginOrder tracks whether a date, calendar period, or timestamp value
// originated from the open test's inbound request or an earlier recorded
// answer, strictly for CANDIDATE ORDERING (equal vs moving clock).
//
// IMPORTANT: Date origin is NEVER wired into dynamicval.Options.IsKnownValue
// and NEVER used to return VerdictDifferent or refuse a call.
//
//   - A zoned time-of-day instant (non-midnight UTC) seen in an earlier
//     recorded answer or inbound request participates in ordering across
//     unambiguous UTC-instant spellings.
//   - A plain calendar date, midnight-UTC date, or calendar period participates
//     when it came from the open test's inbound request, OR when it appeared in
//     an earlier recorded answer AND FirstCallDateFromRequestOrAnswer is true
//     for that call kind in the test.
type DateOriginOrder struct {
	mu                               sync.RWMutex
	firstCallDateFromRequestOrAnswer bool
	setIdx                           *dynamicval.KnownSet
	inboundIdx                       *dynamicval.KnownSet
	cachedAnswers                    *sharedAnswerDateIndex

	answerTimeInstants map[int64]struct{}
	answerPlainDates   map[int]struct{}
	answerPeriods      map[string]struct{}

	inboundTimeInstants map[int64]struct{}
	inboundPlainDates   map[int]struct{}
	inboundPeriods      map[string]struct{}
}

// NewDateOriginOrder constructs a standalone DateOriginOrder for candidate
// ordering only (never for IsKnownValue or VerdictDifferent).
func NewDateOriginOrder(firstCallDateFromRequestOrAnswer bool) *DateOriginOrder {
	return &DateOriginOrder{
		firstCallDateFromRequestOrAnswer: firstCallDateFromRequestOrAnswer,
	}
}

// FirstCallDateFromRequestOrAnswer reports whether plain dates and periods
// from earlier answers participate in candidate ordering for this call kind.
func (p *DateOriginOrder) FirstCallDateFromRequestOrAnswer() bool {
	if p == nil {
		return false
	}
	p.mu.RLock()
	v := p.firstCallDateFromRequestOrAnswer
	p.mu.RUnlock()
	return v
}

// SetFirstCallDateFromRequestOrAnswer updates whether plain dates and periods
// from earlier answers participate in candidate ordering for this call kind.
func (p *DateOriginOrder) SetFirstCallDateFromRequestOrAnswer(v bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.firstCallDateFromRequestOrAnswer = v
	p.mu.Unlock()
}

// RecordInboundValue records an unambiguous date, timestamp, or calendar period
// from the open test's inbound request (for candidate ordering only). Untyped
// bare numbers are ignored; zone-less datetimes do not populate zoned UTC sets.
func (p *DateOriginOrder) RecordInboundValue(v string) {
	if p == nil || v == "" {
		return
	}
	p.mu.Lock()
	if t, hasTime, zoned, ok := dynamicval.ParseUTCInstantTyped(v, dynamicval.DateTypeUntyped, ""); ok {
		u := t.UTC()
		if hasTime {
			if zoned && !isUTCClockMidnight(u) {
				if p.inboundTimeInstants == nil {
					p.inboundTimeInstants = make(map[int64]struct{})
				}
				p.inboundTimeInstants[u.UnixNano()] = struct{}{}
			} else if zoned && isUTCClockMidnight(u) {
				if p.inboundPlainDates == nil {
					p.inboundPlainDates = make(map[int]struct{})
				}
				p.inboundPlainDates[utcEpochDay(u)] = struct{}{}
			}
		} else {
			if p.inboundPlainDates == nil {
				p.inboundPlainDates = make(map[int]struct{})
			}
			p.inboundPlainDates[utcEpochDay(u)] = struct{}{}
		}
	} else if norm := normalizePolicyPeriod(v); norm != "" {
		if p.inboundPeriods == nil {
			p.inboundPeriods = make(map[string]struct{})
		}
		p.inboundPeriods[norm] = struct{}{}
	}
	p.mu.Unlock()
}

// RecordInboundPGBinary records a PostgreSQL 8-byte binary timestamp from the
// open test's inbound request ONLY when oid is 1184 (timestamptz, zoned UTC).
// Untyped bytes and bigint OIDs are ignored.
func (p *DateOriginOrder) RecordInboundPGBinary(b []byte, oid uint32) {
	if p == nil {
		return
	}
	t, zoned, ok := dynamicval.ParsePGBinaryTimestampOID(b, oid)
	if !ok || !zoned {
		return
	}
	p.RecordInboundValue(t.UTC().Format(time.RFC3339Nano))
}

// RecordAnswerValue records an unambiguous date, timestamp, or calendar period
// seen in an earlier recorded answer (for candidate ordering only).
func (p *DateOriginOrder) RecordAnswerValue(v string) {
	if p == nil || v == "" {
		return
	}
	p.mu.Lock()
	if t, hasTime, zoned, ok := dynamicval.ParseUTCInstantTyped(v, dynamicval.DateTypeUntyped, ""); ok {
		u := t.UTC()
		if hasTime {
			if zoned && !isUTCClockMidnight(u) {
				if p.answerTimeInstants == nil {
					p.answerTimeInstants = make(map[int64]struct{})
				}
				p.answerTimeInstants[u.UnixNano()] = struct{}{}
			} else if zoned && isUTCClockMidnight(u) {
				if p.answerPlainDates == nil {
					p.answerPlainDates = make(map[int]struct{})
				}
				p.answerPlainDates[utcEpochDay(u)] = struct{}{}
			}
		} else {
			if p.answerPlainDates == nil {
				p.answerPlainDates = make(map[int]struct{})
			}
			p.answerPlainDates[utcEpochDay(u)] = struct{}{}
		}
	} else if norm := normalizePolicyPeriod(v); norm != "" {
		if p.answerPeriods == nil {
			p.answerPeriods = make(map[string]struct{})
		}
		p.answerPeriods[norm] = struct{}{}
	}
	p.mu.Unlock()
}

// RecordAnswerPGBinary records a PostgreSQL 8-byte binary timestamp seen in an
// earlier recorded answer ONLY when oid is 1184 (timestamptz, zoned UTC).
func (p *DateOriginOrder) RecordAnswerPGBinary(b []byte, oid uint32) {
	if p == nil {
		return
	}
	t, zoned, ok := dynamicval.ParsePGBinaryTimestampOID(b, oid)
	if !ok || !zoned {
		return
	}
	p.RecordAnswerValue(t.UTC().Format(time.RFC3339Nano))
}

// IsInboundDate reports whether v matches a date, timestamp, or period from
// the open test's inbound request (ordering only).
func (p *DateOriginOrder) IsInboundDate(v string) bool {
	if p == nil || v == "" {
		return false
	}
	if p.inboundIdx != nil && p.inboundIdx.FromOutside(v) {
		return true
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if t, hasTime, zoned, ok := dynamicval.ParseUTCInstantTyped(v, dynamicval.DateTypeUntyped, ""); ok {
		u := t.UTC()
		if hasTime {
			if !zoned {
				return false
			}
			if !isUTCClockMidnight(u) {
				_, found := p.inboundTimeInstants[u.UnixNano()]
				return found
			}
		}
		if _, found := p.inboundPlainDates[utcEpochDay(u)]; found {
			return true
		}
		if p.inboundIdx != nil {
			if p.inboundIdx.FromOutside(u.Format("2006-01-02")) {
				return true
			}
		}
		return false
	}
	if norm := normalizePolicyPeriod(v); norm != "" {
		_, found := p.inboundPeriods[norm]
		return found
	}
	return false
}

// IsOrderKnownDate reports whether v has an inbound or earlier-answer origin
// for candidate ordering ONLY (equal vs moving clock). Callers MUST NEVER use
// this for IsKnownValue or VerdictDifferent.
func (p *DateOriginOrder) IsOrderKnownDate(v string) bool {
	if p == nil || v == "" {
		return false
	}
	if p.IsInboundDate(v) {
		return true
	}

	p.mu.RLock()
	allowPlain := p.firstCallDateFromRequestOrAnswer
	cached := p.cachedAnswers
	setIdx := p.setIdx

	if t, hasTime, zoned, ok := dynamicval.ParseUTCInstantTyped(v, dynamicval.DateTypeUntyped, ""); ok {
		u := t.UTC()
		if hasTime {
			if !zoned {
				p.mu.RUnlock()
				return false
			}
			if !isUTCClockMidnight(u) {
				nano := u.UnixNano()
				_, foundLocal := p.answerTimeInstants[nano]
				p.mu.RUnlock()
				if foundLocal {
					return true
				}
				if cached != nil && cached.hasTimeInstant(nano) {
					return true
				}
				return setIdx != nil && setIdx.IsAnswerDate(v)
			}
		}
		if !allowPlain {
			p.mu.RUnlock()
			return false
		}
		day := utcEpochDay(u)
		_, foundLocal := p.answerPlainDates[day]
		p.mu.RUnlock()
		if foundLocal {
			return true
		}
		if cached != nil && cached.hasPlainDate(day) {
			return true
		}
		if setIdx != nil && (setIdx.IsAnswerDate(v) || setIdx.IsAnswerDate(u.Format("2006-01-02"))) {
			return true
		}
		return false
	}

	if !allowPlain {
		p.mu.RUnlock()
		return false
	}
	norm := normalizePolicyPeriod(v)
	_, foundLocal := p.answerPeriods[norm]
	p.mu.RUnlock()
	if foundLocal {
		return true
	}
	if cached != nil && norm != "" && cached.hasPeriod(norm) {
		return true
	}
	return setIdx != nil && setIdx.IsAnswerDate(v)
}

// ApplySharedDateOrderOptions builds dynamicval.Options from
// DynamicValOptions(db, recordedAt) and wires DateOriginOrder ONLY into the
// candidate-ordering hook (opts.IsKnownDate, consulted exclusively by
// SameClockDistance / EvaluateMovingTime and NEVER by Classify / IsKnownValue).
func ApplySharedDateOrderOptions(db MockMemDb, recordedAt time.Time, firstCallDateFromRequestOrAnswer bool) dynamicval.Options {
	opts := DynamicValOptions(db, recordedAt)
	order := SharedDateOrderFor(db, firstCallDateFromRequestOrAnswer)
	if order != nil {
		opts.IsKnownDate = order.IsOrderKnownDate
	}
	return opts
}

// SharedDateOrderFor returns a DateOriginOrder wired to db's set-wide origin
// index, inbound origin index, and cached cross-spelling answer-date index
// strictly for candidate ordering (never for refusal).
func SharedDateOrderFor(db MockMemDb, firstCallDateFromRequestOrAnswer bool) *DateOriginOrder {
	p := NewDateOriginOrder(firstCallDateFromRequestOrAnswer)
	if db == nil {
		return p
	}
	res, inboundIdx, unread, okExact := dynamicValOriginState(db)
	if okExact && !res.incomplete && res.known != nil {
		p.setIdx = res.known
	}
	if !unread && inboundIdx != nil {
		p.inboundIdx = inboundIdx
	}
	p.cachedAnswers = sharedAnswerDatesOf(db)
	return p
}

// ---------------------------------------------------------------------------
// Per-set cached second-round memory & answer-date index (WhenRestaged-safe)
// ---------------------------------------------------------------------------

type sharedDateMemorySlot struct{}

type sharedDateMemoryCache struct {
	mu    sync.Mutex
	epoch uint64
	mem   *dynamicval.SecondRoundDateMemory
}

func (c *sharedDateMemoryCache) invalidateIfStale(db MockMemDb) bool {
	cur, ok := originIndexKey(db)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mem == nil {
		return true
	}
	if !ok || cur == 0 || !KeptGeneration(cur) || cur != c.epoch {
		c.mem = nil
		c.epoch = 0
		return true
	}
	return false
}

func (c *sharedDateMemoryCache) armWhenRestaged(db MockMemDb) {
	target := unwrapRootMockMemDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(target, sharedDateMemorySlot{}, func() {
		if !c.invalidateIfStale(target) && !inArm.Load() {
			c.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	c.invalidateIfStale(target)
}

// SharedDateMemoryFor returns a concurrency-safe SecondRoundDateMemory scoped
// to db's current staging epoch (or a fresh instance if db does not implement
// ParserKeep).
func SharedDateMemoryFor(db MockMemDb) *dynamicval.SecondRoundDateMemory {
	if db == nil {
		return dynamicval.NewSecondRoundDateMemory()
	}
	epoch, hasEpoch := originIndexKey(db)
	if !hasEpoch || epoch == 0 || !KeptGeneration(epoch) {
		return dynamicval.NewSecondRoundDateMemory()
	}
	v, ok := Keep(db, sharedDateMemorySlot{}, func() any { return &sharedDateMemoryCache{} })
	if !ok {
		return dynamicval.NewSecondRoundDateMemory()
	}
	cache, ok := v.(*sharedDateMemoryCache)
	if !ok || cache == nil {
		return dynamicval.NewSecondRoundDateMemory()
	}
	cache.mu.Lock()
	if cache.mem != nil && cache.epoch == epoch {
		mem := cache.mem
		cache.mu.Unlock()
		return mem
	}
	mem := dynamicval.NewSecondRoundDateMemory()
	cache.mem = mem
	cache.epoch = epoch
	cache.mu.Unlock()
	cache.armWhenRestaged(db)
	return mem
}

type sharedAnswerDateSlot struct{}

type sharedAnswerDateIndex struct {
	timeInstants map[int64]struct{}
	plainDates   map[int]struct{}
	periods      map[string]struct{}
}

func (idx *sharedAnswerDateIndex) hasTimeInstant(nano int64) bool {
	if idx == nil || len(idx.timeInstants) == 0 {
		return false
	}
	_, ok := idx.timeInstants[nano]
	return ok
}

func (idx *sharedAnswerDateIndex) hasPlainDate(day int) bool {
	if idx == nil || len(idx.plainDates) == 0 {
		return false
	}
	_, ok := idx.plainDates[day]
	return ok
}

func (idx *sharedAnswerDateIndex) hasPeriod(norm string) bool {
	if idx == nil || len(idx.periods) == 0 {
		return false
	}
	_, ok := idx.periods[norm]
	return ok
}

type sharedAnswerDateFlight struct {
	done chan struct{}
	idx  *sharedAnswerDateIndex
}

type sharedAnswerDateCache struct {
	mu       sync.Mutex
	epoch    uint64
	built    bool
	idx      *sharedAnswerDateIndex
	inFlight map[uint64]*sharedAnswerDateFlight
}

func (c *sharedAnswerDateCache) invalidateIfStale(db MockMemDb) bool {
	cur, ok := originIndexKey(db)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.built {
		return true
	}
	if !ok || cur == 0 || !KeptGeneration(cur) || cur != c.epoch {
		c.built = false
		c.idx = nil
		return true
	}
	return false
}

func (c *sharedAnswerDateCache) armWhenRestaged(db MockMemDb) {
	target := unwrapRootMockMemDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(target, sharedAnswerDateSlot{}, func() {
		if !c.invalidateIfStale(target) && !inArm.Load() {
			c.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	c.invalidateIfStale(target)
}

func (c *sharedAnswerDateCache) getOrBuild(db MockMemDb) *sharedAnswerDateIndex {
	epoch, hasEpoch := originIndexKey(db)
	if !hasEpoch || epoch == 0 || !KeptGeneration(epoch) {
		return buildSharedAnswerDateIndex(db)
	}
	c.mu.Lock()
	if c.built && c.epoch == epoch {
		idx := c.idx
		c.mu.Unlock()
		return idx
	}
	if c.inFlight == nil {
		c.inFlight = make(map[uint64]*sharedAnswerDateFlight)
	}
	if f, waiting := c.inFlight[epoch]; waiting {
		c.mu.Unlock()
		<-f.done
		return f.idx
	}
	f := &sharedAnswerDateFlight{done: make(chan struct{})}
	c.inFlight[epoch] = f
	c.mu.Unlock()

	idx := buildSharedAnswerDateIndex(db)
	epochAfter, okAfter := originIndexKey(db)
	stale := !okAfter || epochAfter != epoch || !KeptGeneration(epochAfter)

	stored := false
	c.mu.Lock()
	f.idx = idx
	delete(c.inFlight, epoch)
	if !stale && epoch > c.epoch {
		c.epoch = epoch
		c.built = true
		c.idx = idx
		stored = true
	}
	close(f.done)
	c.mu.Unlock()

	if stored {
		c.armWhenRestaged(db)
	}
	return idx
}

func sharedAnswerDatesOf(db MockMemDb) *sharedAnswerDateIndex {
	if db == nil {
		return nil
	}
	if v, ok := Keep(db, sharedAnswerDateSlot{}, func() any { return &sharedAnswerDateCache{} }); ok {
		if cache, ok := v.(*sharedAnswerDateCache); ok && cache != nil {
			return cache.getOrBuild(db)
		}
	}
	return buildSharedAnswerDateIndex(db)
}

func buildSharedAnswerDateIndex(db MockMemDb) *sharedAnswerDateIndex {
	if db == nil {
		return nil
	}
	idx := &sharedAnswerDateIndex{
		timeInstants: make(map[int64]struct{}),
		plainDates:   make(map[int]struct{}),
		periods:      make(map[string]struct{}),
	}
	whole, err := RangeAllRecordedSet(db, func(_ string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil || m == nil {
			return true
		}
		if m.HasSpilledResponse() {
			cp := m.ShallowCopy()
			if herr := cp.HydrateResponse(); herr == nil {
				m = cp
			}
		}
		collectMockAnswerDates(idx, m)
		return true
	})
	if err != nil || !whole {
		if len(idx.timeInstants) == 0 && len(idx.plainDates) == 0 && len(idx.periods) == 0 {
			return nil
		}
	}
	return idx
}

type dateBag struct {
	timeInstants map[int64]struct{}
	plainDates   map[int]struct{}
	periods      map[string]struct{}
}

func (b *dateBag) addValue(v string) {
	if v == "" {
		return
	}
	if t, hasTime, zoned, ok := dynamicval.ParseUTCInstantTyped(v, dynamicval.DateTypeUntyped, ""); ok {
		u := t.UTC()
		if hasTime {
			if zoned && !isUTCClockMidnight(u) {
				if b.timeInstants == nil {
					b.timeInstants = make(map[int64]struct{})
				}
				b.timeInstants[u.UnixNano()] = struct{}{}
			} else if zoned && isUTCClockMidnight(u) {
				if b.plainDates == nil {
					b.plainDates = make(map[int]struct{})
				}
				b.plainDates[utcEpochDay(u)] = struct{}{}
			}
		} else {
			if b.plainDates == nil {
				b.plainDates = make(map[int]struct{})
			}
			b.plainDates[utcEpochDay(u)] = struct{}{}
		}
		return
	}
	if norm := normalizePolicyPeriod(v); norm != "" {
		if b.periods == nil {
			b.periods = make(map[string]struct{})
		}
		b.periods[norm] = struct{}{}
	}
}

// addBytes scans untyped binary payloads for unambiguous text dates only.
// Never guesses 8-byte binary blobs as PG timestamps without a verified OID.
func (b *dateBag) addBytes(raw []byte) {
	if len(raw) > 0 {
		b.addText(string(raw))
	}
}

func (b *dateBag) addText(text string) {
	if text == "" {
		return
	}
	// Quick scan for BSON {"$date":...} objects first so extended JSON dates
	// are captured intact before token splitting.
	if strings.Contains(text, `"$date"`) {
		scanBSONDatesInText(text, b.addValue)
	}
	// Split on structural JSON/SQL/URL/whitespace delimiters while preserving
	// ISO-8601 and space-separated SQL timestamps.
	n := len(text)
	for i := 0; i < n; {
		for i < n && isAnswerDateSplitByte(text[i]) {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && !isAnswerDateSplitByte(text[i]) {
			i++
		}
		tok := text[start:i]
		// Preserve space-separated SQL timestamps ("2026-12-23 10:00:00+00").
		if len(tok) == 10 && tok[4] == '-' && tok[7] == '-' && i+9 <= n && text[i] == ' ' &&
			text[i+3] == ':' && text[i+6] == ':' {
			j := i + 1
			for j < n && !isAnswerDateSplitByte(text[j]) {
				j++
			}
			full := text[start:j]
			if _, hasTime, ok := dynamicval.ParseUTCInstant(full); ok && hasTime {
				b.addValue(full)
				i = j
				continue
			}
		}
		b.addValue(tok)
	}
}

func scanBSONDatesInText(text string, emit func(string)) {
	pos := 0
	for {
		idx := strings.Index(text[pos:], `"$date"`)
		if idx < 0 {
			return
		}
		keyPos := pos + idx
		open := keyPos - 1
		for open >= pos && (text[open] == ' ' || text[open] == '\t' || text[open] == '\r' || text[open] == '\n') {
			open--
		}
		if open >= 0 && text[open] == '{' {
			depth := 0
			end := -1
			limit := open + 128
			if limit > len(text) {
				limit = len(text)
			}
			for j := open; j < limit; j++ {
				if text[j] == '{' {
					depth++
				} else if text[j] == '}' {
					depth--
					if depth == 0 {
						end = j + 1
						break
					}
				}
			}
			if end > open {
				emit(text[open:end])
				pos = end
				continue
			}
		}
		pos = keyPos + len(`"$date"`)
	}
}

func isAnswerDateSplitByte(c byte) bool {
	if c <= 0x20 || c >= 0x7f {
		return true
	}
	switch c {
	case '"', '\'', ',', ';', '{', '}', '[', ']', '(', ')', '?', '&', '=', '<', '>':
		return true
	}
	return false
}

func collectMockAnswerDates(dst *sharedAnswerDateIndex, m *models.Mock) {
	if m == nil {
		return
	}
	var reqBag, respBag dateBag
	spec := &m.Spec

	if req := spec.HTTPReq; req != nil {
		reqBag.addText(req.URL)
		for _, v := range req.URLParams {
			reqBag.addValue(v)
			reqBag.addText(v)
		}
		if req.Body != "" {
			reqBag.addText(req.Body)
		}
	}
	if resp := spec.HTTPResp; resp != nil {
		for k, v := range resp.Header {
			if isTimeResponseHeader(k) {
				continue
			}
			respBag.addValue(v)
			respBag.addText(v)
		}
		if resp.Body != "" {
			respBag.addText(resp.Body)
		}
	}

	if req := spec.HTTP2Req; req != nil {
		for _, v := range req.Headers {
			reqBag.addText(v)
		}
		if req.Body != "" {
			reqBag.addText(req.Body)
		}
	}
	if resp := spec.HTTP2Resp; resp != nil {
		for k, v := range resp.Headers {
			if isTimeResponseHeader(k) {
				continue
			}
			respBag.addValue(v)
			respBag.addText(v)
		}
		if resp.Body != "" {
			respBag.addText(resp.Body)
		}
	}

	if req := spec.GRPCReq; req != nil && req.Body.DecodedData != "" {
		reqBag.addText(req.Body.DecodedData)
	}
	if resp := spec.GRPCResp; resp != nil && resp.Body.DecodedData != "" {
		respBag.addText(resp.Body.DecodedData)
	}

	for i := range spec.GenericRequests {
		collectPayloadDates(&reqBag, &spec.GenericRequests[i])
	}
	for i := range spec.GenericResponses {
		collectPayloadDates(&respBag, &spec.GenericResponses[i])
	}

	for i := range spec.MongoRequests {
		collectMongoDates(&reqBag, spec.MongoRequests[i].Message)
	}
	for i := range spec.MongoResponses {
		collectMongoDates(&respBag, spec.MongoResponses[i].Message)
	}

	for i := range spec.MySQLRequests {
		collectMySQLDates(&reqBag, spec.MySQLRequests[i].Message)
	}
	for i := range spec.MySQLResponses {
		collectMySQLDates(&respBag, spec.MySQLResponses[i].Message)
	}

	if pg3 := spec.PostgresV3; pg3 != nil {
		if q := pg3.Query; q != nil {
			reqBag.addText(q.SQLNormalized)
			for _, c := range q.BindValues {
				collectAnyDates(&reqBag, c.Value)
			}
			for _, c := range q.Literals {
				collectAnyDates(&reqBag, c.Value)
			}
			if resp := q.Response; resp != nil {
				for _, row := range resp.Rows {
					for _, c := range row {
						collectAnyDates(&respBag, c.Value)
					}
				}
			}
		}
		if d := pg3.Data; d != nil {
			for _, row := range d.Rows {
				for _, c := range row {
					collectAnyDates(&respBag, c.Value)
				}
			}
		}
	}

	// Merge only non-echoed answer dates/instants into dst.
	for nano := range respBag.timeInstants {
		if _, echoed := reqBag.timeInstants[nano]; !echoed {
			dst.timeInstants[nano] = struct{}{}
		}
	}
	for day := range respBag.plainDates {
		if _, echoed := reqBag.plainDates[day]; !echoed {
			dst.plainDates[day] = struct{}{}
		}
	}
	for per := range respBag.periods {
		if _, echoed := reqBag.periods[per]; !echoed {
			dst.periods[per] = struct{}{}
		}
	}
}

func collectPayloadDates(b *dateBag, p *models.Payload) {
	if p == nil {
		return
	}
	for i := range p.Message {
		msg := &p.Message[i]
		if msg.Data == "" {
			continue
		}
		if strings.EqualFold(msg.Type, "binary") || strings.EqualFold(msg.Type, "base64") {
			if dec, err := base64.StdEncoding.DecodeString(msg.Data); err == nil && len(dec) > 0 {
				b.addBytes(dec)
				continue
			}
		}
		b.addText(msg.Data)
	}
}

func collectMongoDates(b *dateBag, msg interface{}) {
	switch v := msg.(type) {
	case *models.MongoOpMessage:
		if v != nil {
			for _, sec := range v.Sections {
				b.addText(sec)
			}
		}
	case models.MongoOpMessage:
		for _, sec := range v.Sections {
			b.addText(sec)
		}
	case *models.MongoOpReply:
		if v != nil {
			for _, doc := range v.Documents {
				b.addText(doc)
			}
		}
	case models.MongoOpReply:
		for _, doc := range v.Documents {
			b.addText(doc)
		}
	case *models.MongoOpQuery:
		if v != nil {
			b.addText(v.Query)
		}
	case models.MongoOpQuery:
		b.addText(v.Query)
	}
}

func collectMySQLDates(b *dateBag, msg interface{}) {
	switch v := msg.(type) {
	case *mysql.QueryPacket:
		if v != nil {
			b.addText(v.Query)
		}
	case *mysql.TextResultSet:
		if v != nil {
			for _, row := range v.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					collectAnyDates(b, col.Value)
				}
			}
		}
	case *mysql.BinaryProtocolResultSet:
		if v != nil {
			for _, row := range v.Rows {
				if row == nil {
					continue
				}
				for _, col := range row.Values {
					collectAnyDates(b, col.Value)
				}
			}
		}
	}
}

func collectAnyDates(b *dateBag, v interface{}) {
	switch x := v.(type) {
	case string:
		b.addValue(x)
		b.addText(x)
	case []byte:
		b.addBytes(x)
	case time.Time:
		if !x.IsZero() {
			b.addValue(x.UTC().Format(time.RFC3339Nano))
		}
	case *time.Time:
		if x != nil && !x.IsZero() {
			b.addValue(x.UTC().Format(time.RFC3339Nano))
		}
	}
}

func isUTCClockMidnight(u time.Time) bool {
	return u.Hour() == 0 && u.Minute() == 0 && u.Second() == 0 && u.Nanosecond() == 0
}

func utcEpochDay(u time.Time) int {
	return int(time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).Unix() / 86400)
}

func normalizePolicyPeriod(raw string) string {
	s := strings.TrimSpace(raw)
	n := len(s)
	if n < 3 || n > 10 {
		return ""
	}
	// Accept YYYY-MM, YYYY/MM, YYYY.MM, YYYY-Www, YYYYWww, YYYY-Qn, YYYYQn,
	// YYYYMM, YYYY, and English month/weekday names.
	low := strings.ToLower(s)
	switch low {
	case "jan", "feb", "mar", "apr", "may", "jun",
		"jul", "aug", "sep", "oct", "nov", "dec",
		"january", "february", "march", "april", "june", "july",
		"august", "september", "october", "november", "december",
		"sun", "mon", "tue", "wed", "thu", "fri", "sat",
		"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday":
		return low
	}
	if n == 7 && (s[4] == '-' || s[4] == '/' || s[4] == '.') && allASCIIDigits(s[:4]) && allASCIIDigits(s[5:]) {
		return s[:4] + "-" + s[5:]
	}
	if n == 7 && low[4] == 'w' && allASCIIDigits(s[:4]) && allASCIIDigits(s[5:]) {
		return s[:4] + "-w" + s[5:]
	}
	if n == 8 && (s[4] == '-' || s[4] == '/' || s[4] == '_') && low[5] == 'w' && allASCIIDigits(s[:4]) && allASCIIDigits(s[6:]) {
		return s[:4] + "-w" + s[6:]
	}
	if n == 6 && low[4] == 'q' && allASCIIDigits(s[:4]) && allASCIIDigits(s[5:]) {
		return s[:4] + "-q" + s[5:]
	}
	if n == 7 && (s[4] == '-' || s[4] == '/' || s[4] == '_') && low[5] == 'q' && allASCIIDigits(s[:4]) && allASCIIDigits(s[6:]) {
		return s[:4] + "-q" + s[6:]
	}
	return ""
}

func allASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}
