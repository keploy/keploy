package proxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/fnv"
	"math/bits"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// maxAppStartDiskBgScan bounds the number of off-heap explicit worker/startup
// recordings decoded from ExactPoolWindow on a single app-start miss so a set
// with thousands of explicit worker mocks cannot trigger an unbounded O(N)
// disk decode storm at startup.
const maxAppStartDiskBgScan = 512

// appStartSmallBucketCap is the bucket size below which a small per-bucket
// lazy parse cache is kept. Above this threshold (e.g. 30,000 recordings on
// ONE polling route), the bucket builds an 8-byte shape-key index and discards
// every parsed tree immediately so live heap stays flat and lookup stays O(1).
const appStartSmallBucketCap = 8

// appStartBucketKey partitions app-start hidden background recordings by
// protocol-native shape within a kind:
//   - Mongo OP_MSG:  (op, collection)
//   - Mongo OP_QUERY: ("$query", fullCollectionName)
//   - HTTP / HTTP2:  (METHOD, path)
type appStartBucketKey struct {
	key1 string
	key2 string
}

type appStartBgIndex struct {
	stagingEpoch uint64
	install      *backgroundInstall
	view         *exactView
	byKind       map[models.Kind]*appStartKindIndex
}

type appStartKindIndex struct {
	recs    []models.BackgroundRecording
	buckets map[appStartBucketKey]*appStartBucket
}

type appStartBucket struct {
	large   bool
	indices []uint32

	// Small-bucket path (len(indices) <= appStartSmallBucketCap).
	smallOnce sync.Once
	smallRecs []*appStartIndexedRec

	// Large-bucket path (len(indices) > appStartSmallBucketCap): compact 8-byte
	// time-erased shape hash -> recording index(es) into kindIndex.recs, with
	// zero parsed JSON/URL/header trees retained in RAM.
	shapeOnce    sync.Once
	byShapeFirst map[uint64]uint32
	byShapeExtra map[uint64][]uint32
}

type appStartShapeRepKey struct {
	shape    uint64
	dest     string
	recDay   int64
	offsetsH uint64
}

type appStartIndexedRec struct {
	mock *models.Mock
	dest string

	parseOnce sync.Once
	parsed    *parsedRecAppStart
}

type parsedRecAppStart struct {
	ok bool

	// Mongo fields.
	mongoOpMsg    bool
	mongoDB       string
	mongoOp       string
	mongoColl     string
	mongoFullColl string
	mongoClean    map[string]any
	mongoDocs     any
	mongoSeqs     any

	// HTTP / HTTP2 fields.
	httpMethod     string
	httpPath       string
	httpQuery      url.Values
	httpAuth       map[string]string
	httpBody       string
	httpBodyJSON   any
	httpBodyJSONOK bool
}

type parsedLiveAppStartMiss struct {
	kind      models.Kind
	dest      string
	bucketKey appStartBucketKey

	// Mongo fields.
	mongoOpMsg    bool
	mongoDB       string
	mongoOp       string
	mongoColl     string
	mongoFullColl string
	mongoClean    map[string]any
	mongoDocs     any
	mongoSeqs     any

	// HTTP / HTTP2 fields.
	httpMethod     string
	httpTarget     string
	httpPath       string
	httpQuery      url.Values
	httpAuth       map[string]string
	httpBody       string
	httpBodyJSON   any
	httpBodyJSONOK bool
}

// isAppStartHiddenBackgroundName reports whether name refers to a set
// background (worker:) recording rather than another test's owned mock.
// At app start, IsAppStartHidden hides later-pause worker: mocks from the
// start view, so a parser's NotOwned lookup (FindStagedNotOwned) can match a
// verbatim startup poll against its own later-pause worker: recording and
// stamp NotOwned=true. Allowing only background names here lets the app-start
// notice classify those verbatim later-pause worker hits without ever
// excusing a call that belongs to another test.
func (m *MockManager) isAppStartHiddenBackgroundName(name string) bool {
	if m == nil || name == "" {
		return false
	}
	if m.isBackgroundMockName(name) {
		return true
	}
	if v := m.exactView(); v != nil {
		if _, own := v.index[name]; own {
			return false
		}
	}
	if !m.IsExplicitWorkerOrStartup(name) {
		return false
	}
	if in := m.background.Load(); in != nil && len(in.startup) > 0 && in.startup[name] && provenswitch.ExactMatching() {
		return false
	}
	return true
}

// matchesAppStartHiddenBackground reports whether a miss filed before the
// set's first test matches one of the set's later-pause background recordings
// that was hidden solely by IsAppStartHidden.
//
// The start rule itself stays untouched: no recording of a later pause is ever
// served at app start. This check runs only when recording the miss so a
// genuine later-pause background poll (same call and login, equal or differing
// only in a measured timestamp verified by the shared dynamicval judge) is
// classified as a background notice (OutsideTestMisses) in both modes, while a
// start call recorded nowhere, differing in any non-time value, or recorded
// only with another login stays Background=false and still fails the set under
// KEPLOY_PROVEN=1.
func (m *MockManager) matchesAppStartHiddenBackground(ctx context.Context, r *models.MockMismatchReport) bool {
	if m == nil || r == nil || m.closed.Load() {
		return false
	}
	v := m.activeReadView()
	if v == nil || !v.atAppStart || v.startSchedule.Len() == 0 {
		if m.appStartBgIdx.Load() != nil {
			m.appStartBgIdx.Store(nil)
		}
		return false
	}
	kind, ok := appStartBackgroundKind(r.Protocol)
	if !ok {
		return false
	}
	wallNow := r.At
	if wallNow.IsZero() {
		wallNow = time.Now()
	}
	liveNow := integrations.AppClockNow(m, wallNow)

	live, ok := m.parseLiveAppStartMiss(kind, r)
	if !ok {
		return false
	}

	if in := m.background.Load(); in != nil {
		if ki := m.getOrBuildAppStartBgKindIndex(v, in, kind); ki != nil {
			if b := ki.buckets[live.bucketKey]; b != nil {
				if b.matchLive(m, ki.recs, live, liveNow) {
					return true
				}
			}
		}
	}
	if pw := m.activeExactPoolWindow(); pw.isActiveFor(m) && ExactPoolKeyPagedKind(kind) {
		diskKeys := live.diskWindowKeys()
		matched := false
		scanned := 0
		pw.StreamBackgroundRecordingsByKeys(ctx, kind, diskKeys, 64, func(name string) bool {
			return m.IsExplicitWorkerOrStartup(name)
		}, func(chunk []models.BackgroundRecording) bool {
			for _, rec := range chunk {
				if scanned >= maxAppStartDiskBgScan {
					return false
				}
				if rec.Mock == nil || !m.isAppStartHiddenIn(v, rec.Mock) {
					continue
				}
				scanned++
				recKey, ok := extractRecordedAppStartKey(rec.Mock)
				if !ok || recKey != live.bucketKey {
					continue
				}
				recDest := normalizeAppStartDest(appStartMockDestination(rec.Mock))
				if live.dest != "" && recDest != "" && !sameAppStartDestinationNormalized(live.dest, recDest) {
					continue
				}
				recParsed := m.parseRecordedAppStart(rec.Mock)
				if recParsed != nil && recParsed.ok && appStartParsedMatches(live, rec.Mock, recParsed, liveNow) {
					matched = true
					return false
				}
			}
			return scanned < maxAppStartDiskBgScan
		})
		return matched
	}
	return false
}

func (b *appStartBucket) matchLive(m *MockManager, recs []models.BackgroundRecording, live *parsedLiveAppStartMiss, liveNow time.Time) bool {
	if !b.large {
		b.smallOnce.Do(func() {
			list := make([]*appStartIndexedRec, 0, len(b.indices))
			for _, idx := range b.indices {
				mk := recs[idx].Mock
				list = append(list, &appStartIndexedRec{
					mock: mk,
					dest: normalizeAppStartDest(appStartMockDestination(mk)),
				})
			}
			b.smallRecs = list
		})
		for _, entry := range b.smallRecs {
			if live.dest != "" && entry.dest != "" && !sameAppStartDestinationNormalized(live.dest, entry.dest) {
				continue
			}
			recParsed := entry.loadParsed(m)
			if recParsed == nil || !recParsed.ok {
				continue
			}
			if appStartParsedMatches(live, entry.mock, recParsed, liveNow) {
				return true
			}
		}
		return false
	}

	b.ensureShapeIndex(m, recs)
	liveShape := live.shapeHash()
	firstIdx, ok := b.byShapeFirst[liveShape]
	if !ok {
		return false
	}
	checkIdx := func(idx uint32) bool {
		mk := recs[idx].Mock
		recDest := normalizeAppStartDest(appStartMockDestination(mk))
		if live.dest != "" && recDest != "" && !sameAppStartDestinationNormalized(live.dest, recDest) {
			return false
		}
		recParsed := m.parseRecordedAppStart(mk)
		return recParsed != nil && recParsed.ok && appStartParsedMatches(live, mk, recParsed, liveNow)
	}
	if checkIdx(firstIdx) {
		return true
	}
	for _, idx := range b.byShapeExtra[liveShape] {
		if checkIdx(idx) {
			return true
		}
	}
	return false
}

func (b *appStartBucket) ensureShapeIndex(m *MockManager, recs []models.BackgroundRecording) {
	b.shapeOnce.Do(func() {
		first := make(map[uint64]uint32, len(b.indices))
		var extra map[uint64][]uint32
		seenRep := make(map[appStartShapeRepKey]struct{}, min(len(b.indices), 1024))
		for _, idx := range b.indices {
			mk := recs[idx].Mock
			if mk == nil {
				continue
			}
			shape, offsetsH, ok := hashRecordedAppStartMock(mk)
			if !ok {
				continue
			}
			repKey := appStartShapeRepKey{
				shape:    shape,
				dest:     normalizeAppStartDest(appStartMockDestination(mk)),
				recDay:   mk.Spec.ReqTimestampMock.UTC().Unix() / 86400,
				offsetsH: offsetsH,
			}
			if _, dup := seenRep[repKey]; dup {
				continue
			}
			seenRep[repKey] = struct{}{}
			if _, exists := first[shape]; !exists {
				first[shape] = idx
			} else {
				if extra == nil {
					extra = make(map[uint64][]uint32)
				}
				extra[shape] = append(extra[shape], idx)
			}
		}
		b.byShapeFirst = first
		b.byShapeExtra = extra
		// Release the raw index list once the compact 8-byte shape map is built.
		b.indices = nil
	})
}

func (m *MockManager) getOrBuildAppStartBgKindIndex(v *exactView, in *backgroundInstall, kind models.Kind) *appStartKindIndex {
	epoch := m.stagingEpoch.Load()
	if cur := m.appStartBgIdx.Load(); cur != nil && cur.stagingEpoch == epoch && cur.install == in && cur.view == v {
		if ki, ok := cur.byKind[kind]; ok {
			return ki
		}
	}

	m.appStartBgIdxMu.Lock()
	defer m.appStartBgIdxMu.Unlock()

	epoch = m.stagingEpoch.Load()
	cur := m.appStartBgIdx.Load()
	if cur != nil && cur.stagingEpoch == epoch && cur.install == in && cur.view == v {
		if ki, ok := cur.byKind[kind]; ok {
			return ki
		}
	}

	recs := in.of(kind)
	buckets := make(map[appStartBucketKey]*appStartBucket)
	for i, rec := range recs {
		if rec.Mock == nil || !m.isAppStartHiddenIn(v, rec.Mock) {
			continue
		}
		key, ok := extractRecordedAppStartKey(rec.Mock)
		if !ok {
			continue
		}
		b := buckets[key]
		if b == nil {
			b = &appStartBucket{}
			buckets[key] = b
		}
		b.indices = append(b.indices, uint32(i))
	}
	for _, b := range buckets {
		b.large = len(b.indices) > appStartSmallBucketCap
	}
	ki := &appStartKindIndex{recs: recs, buckets: buckets}
	m.appStartIndexBuilds.Add(1)

	nextByKind := make(map[models.Kind]*appStartKindIndex, 4)
	if cur != nil && cur.stagingEpoch == epoch && cur.install == in && cur.view == v {
		for k, existing := range cur.byKind {
			nextByKind[k] = existing
		}
	}
	nextByKind[kind] = ki
	m.appStartBgIdx.Store(&appStartBgIndex{
		stagingEpoch: epoch,
		install:      in,
		view:         v,
		byKind:       nextByKind,
	})
	return ki
}

func (e *appStartIndexedRec) loadParsed(m *MockManager) *parsedRecAppStart {
	e.parseOnce.Do(func() {
		e.parsed = m.parseRecordedAppStart(e.mock)
	})
	return e.parsed
}

func (m *MockManager) parseLiveAppStartMiss(kind models.Kind, r *models.MockMismatchReport) (*parsedLiveAppStartMiss, bool) {
	if r == nil {
		return nil, false
	}
	m.appStartLiveParses.Add(1)
	dest := normalizeAppStartDest(r.Destination)
	switch kind {
	case models.Mongo:
		raw := strings.TrimSpace(r.MatchBody)
		if raw == "" {
			raw = strings.TrimSpace(r.ReceivedReq)
		}
		if raw == "" {
			return nil, false
		}
		liveBody, ok := decodeJSONUseNumber([]byte(raw))
		if !ok {
			return nil, false
		}
		liveMap, ok := liveBody.(map[string]any)
		if !ok {
			return nil, false
		}
		if liveCmd, hasCmd := liveMap["cmd"].(map[string]any); hasCmd {
			liveClean := cleanMongoCommandMap(liveCmd)
			liveDB, _ := liveClean["$db"].(string)
			liveOp, liveColl := extractMongoOpAndCollection(liveClean)
			if liveDB == "" || liveOp == "" || liveColl == "" || liveColl == "$cmd" {
				return nil, false
			}
			return &parsedLiveAppStartMiss{
				kind:       models.Mongo,
				dest:       dest,
				bucketKey:  appStartBucketKey{key1: liveOp, key2: liveColl},
				mongoOpMsg: true,
				mongoDB:    liveDB,
				mongoOp:    liveOp,
				mongoColl:  liveColl,
				mongoClean: liveClean,
				mongoDocs:  liveMap["docs"],
				mongoSeqs:  liveMap["seqs"],
			}, true
		}
		if liveFull, hasColl := liveMap["collection"].(string); hasColl {
			if liveFull == "" || strings.HasSuffix(liveFull, ".$cmd") {
				return nil, false
			}
			return &parsedLiveAppStartMiss{
				kind:          models.Mongo,
				dest:          dest,
				bucketKey:     appStartBucketKey{key1: "$query", key2: liveFull},
				mongoOpMsg:    false,
				mongoFullColl: liveFull,
				mongoClean:    cleanMongoCommandMap(asMap(liveMap["query"])),
			}, true
		}
		return nil, false

	case models.HTTP, models.HTTP2:
		method, target, ok := parseHTTPMismatchSummary(r.ActualSummary)
		if !ok {
			return nil, false
		}
		lu, err := url.Parse(strings.TrimSpace(target))
		if err != nil {
			return nil, false
		}
		// Fail closed when live HTTP headers cannot be extracted from ReceivedReq
		// so an unverified live call (e.g. carrying an auth/tenant header when
		// ReceivedReq was not rendered) can never bypass login isolation.
		liveHeaders, ok := extractLiveHTTPHeaders(r)
		if !ok {
			return nil, false
		}
		liveAuth := collectAppStartLoginHeaders(liveHeaders)
		liveBody := extractLiveHTTPBody(r)
		var liveBodyJSON any
		var liveBodyJSONOK bool
		if liveBody != "" {
			liveBodyJSON, liveBodyJSONOK = decodeJSONUseNumber([]byte(liveBody))
		}
		upperMethod := strings.ToUpper(method)
		return &parsedLiveAppStartMiss{
			kind:           kind,
			dest:           dest,
			bucketKey:      appStartBucketKey{key1: upperMethod, key2: lu.Path},
			httpMethod:     upperMethod,
			httpTarget:     target,
			httpPath:       lu.Path,
			httpQuery:      lu.Query(),
			httpAuth:       liveAuth,
			httpBody:       liveBody,
			httpBodyJSON:   liveBodyJSON,
			httpBodyJSONOK: liveBodyJSONOK,
		}, true

	default:
		return nil, false
	}
}

func (live *parsedLiveAppStartMiss) diskWindowKeys() []string {
	if live == nil {
		return nil
	}
	var synth *models.Mock
	switch live.kind {
	case models.HTTP:
		synth = &models.Mock{
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: time.Unix(1, 0),
				HTTPReq: &models.HTTPReq{
					Method: models.Method(live.httpMethod),
					URL:    live.httpTarget,
				},
			},
		}
	case models.HTTP2:
		synth = &models.Mock{
			Kind: models.HTTP2,
			Spec: models.MockSpec{
				ReqTimestampMock: time.Unix(1, 0),
				HTTP2Req: &models.HTTP2Req{
					Method: models.Method(live.httpMethod),
					URL:    live.httpTarget,
				},
			},
		}
	default:
		return nil
	}
	keys, pinned, _ := integrations.ExtractWindowKeys(synth)
	if pinned || len(keys) == 0 {
		return nil
	}
	return keys
}

func (live *parsedLiveAppStartMiss) shapeHash() uint64 {
	var offAcc uint64
	switch live.kind {
	case models.Mongo:
		if live.mongoOpMsg {
			h := appStartHashPair(0x6d6f6e676f31, live.mongoDB, live.mongoOp, live.mongoColl)
			h = mix64(h ^ hashMongoValue("", live.mongoClean, time.Time{}, &offAcc))
			if live.mongoDocs != nil {
				h = mix64(h ^ mix64(0x646f6373^hashMongoValue("docs", live.mongoDocs, time.Time{}, &offAcc)))
			}
			if live.mongoSeqs != nil {
				h = mix64(h ^ mix64(0x73657173^hashMongoValue("seqs", live.mongoSeqs, time.Time{}, &offAcc)))
			}
			return h
		}
		h := appStartHashPair(0x6d6f6e676f32, live.mongoFullColl, "", "")
		return mix64(h ^ hashMongoValue("", live.mongoClean, time.Time{}, &offAcc))

	case models.HTTP, models.HTTP2:
		return hashHTTPShape(
			live.httpMethod,
			live.httpPath,
			live.httpQuery,
			live.httpAuth,
			live.httpBody,
			live.httpBodyJSON,
			live.httpBodyJSONOK,
			time.Time{},
			&offAcc,
		)
	default:
		return 0
	}
}

// hashRecordedAppStartMock computes the 8-byte time-erased shape hash and
// relative-timestamp offset fingerprint of rec without retaining any parsed
// JSON/URL/header structures in memory.
func hashRecordedAppStartMock(rec *models.Mock) (shape uint64, offsetsH uint64, ok bool) {
	if rec == nil {
		return 0, 0, false
	}
	recTS := rec.Spec.ReqTimestampMock
	switch rec.Kind {
	case models.Mongo:
		if len(rec.Spec.MongoRequests) != 1 || appStartMongoRecordedUser(rec.Spec.Metadata) != "" {
			return 0, 0, false
		}
		recMap, parsed := extractRecordedMongoCanonical(rec.Spec.MongoRequests)
		if !parsed {
			return 0, 0, false
		}
		if recCmd, hasCmd := recMap["cmd"].(map[string]any); hasCmd {
			recDB, _ := recCmd["$db"].(string)
			recOp, recColl := extractMongoOpAndCollection(recCmd)
			if recDB == "" || recOp == "" || recColl == "" || recColl == "$cmd" {
				return 0, 0, false
			}
			h := appStartHashPair(0x6d6f6e676f31, recDB, recOp, recColl)
			h = mix64(h ^ hashMongoCommandMapRaw("", recCmd, recTS, &offsetsH))
			if docs := recMap["docs"]; docs != nil {
				h = mix64(h ^ mix64(0x646f6373^hashMongoValue("docs", docs, recTS, &offsetsH)))
			}
			if seqs := recMap["seqs"]; seqs != nil {
				h = mix64(h ^ mix64(0x73657173^hashMongoValue("seqs", seqs, recTS, &offsetsH)))
			}
			return h, offsetsH, true
		}
		if recFull, hasColl := recMap["collection"].(string); hasColl {
			if recFull == "" || strings.HasSuffix(recFull, ".$cmd") {
				return 0, 0, false
			}
			h := appStartHashPair(0x6d6f6e676f32, recFull, "", "")
			h = mix64(h ^ hashMongoCommandMapRaw("", asMap(recMap["query"]), recTS, &offsetsH))
			return h, offsetsH, true
		}
		return 0, 0, false

	case models.HTTP:
		if rec.Spec.HTTPReq == nil {
			return 0, 0, false
		}
		return hashRecordedHTTPMock(
			string(rec.Spec.HTTPReq.Method),
			rec.Spec.HTTPReq.URL,
			rec.Spec.HTTPReq.Header,
			rec.Spec.HTTPReq.Body,
			recTS,
		)

	case models.HTTP2:
		if rec.Spec.HTTP2Req == nil {
			return 0, 0, false
		}
		return hashRecordedHTTPMock(
			string(rec.Spec.HTTP2Req.Method),
			rec.Spec.HTTP2Req.URL,
			rec.Spec.HTTP2Req.Headers,
			rec.Spec.HTTP2Req.Body,
			recTS,
		)

	default:
		return 0, 0, false
	}
}

func hashRecordedHTTPMock(method, rawURL string, headers map[string]string, body string, recTS time.Time) (uint64, uint64, bool) {
	ru, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return 0, 0, false
	}
	trimmedBody := strings.TrimSpace(body)
	var bodyJSON any
	var bodyJSONOK bool
	if trimmedBody != "" {
		bodyJSON, bodyJSONOK = decodeJSONUseNumber([]byte(trimmedBody))
	}
	var offsetsH uint64
	h := hashHTTPShape(
		strings.ToUpper(strings.TrimSpace(method)),
		ru.Path,
		ru.Query(),
		collectAppStartLoginHeaders(headers),
		trimmedBody,
		bodyJSON,
		bodyJSONOK,
		recTS,
		&offsetsH,
	)
	return h, offsetsH, true
}

func hashHTTPShape(
	method, path string,
	query url.Values,
	auth map[string]string,
	body string,
	bodyJSON any,
	bodyJSONOK bool,
	recTS time.Time,
	offsetsH *uint64,
) uint64 {
	h := appStartHashPair(0x6874747031, method, path, "")
	// Auth headers are never time-erased: distinct logins always hash distinctly.
	if len(auth) > 0 {
		var sum, xor uint64
		for k, v := range auth {
			eh := appStartHashPair(0x61757468, k, v, "")
			sum += eh
			xor ^= eh
		}
		h = mix64(h ^ mix64(sum) ^ bits.RotateLeft64(xor, 17))
	}
	// Query parameters: order-independent across keys, order-preserving per key.
	if len(query) > 0 {
		var sum, xor uint64
		for k, vals := range query {
			kh := appStartHashString(0x716b, k)
			vh := uint64(len(vals))
			for _, v := range vals {
				vh = mix64(vh ^ hashAppStartScalar(k, v, false, false, recTS, offsetsH))
			}
			eh := mix64(kh ^ bits.RotateLeft64(vh, 13))
			sum += eh
			xor ^= eh
		}
		h = mix64(h ^ mix64(sum) ^ bits.RotateLeft64(xor, 23))
	}
	if body != "" {
		if bodyJSONOK {
			h = mix64(h ^ mix64(0x6a626f6479^hashMongoValue("", bodyJSON, recTS, offsetsH)))
		} else {
			h = mix64(h ^ appStartHashString(0x72626f6479, body))
		}
	}
	return h
}

func hashMongoCommandMapRaw(fieldName string, cmd map[string]any, recTS time.Time, offsetsH *uint64) uint64 {
	if len(cmd) == 0 {
		return mix64(0x6d617030)
	}
	_, hasStartTx := cmd["startTransaction"]
	_, hasAutocommit := cmd["autocommit"]
	isTxStmt := hasStartTx || hasAutocommit
	var sum, xor uint64
	count := uint64(0)
	for k, v := range cmd {
		if _, skip := appStartMongoWireMetaKeys[k]; skip {
			continue
		}
		nextField := appStartNextField(fieldName, k)
		if k == "readConcern" {
			if isTxStmt {
				continue
			}
			if rc, ok := v.(map[string]any); ok {
				var rcSum, rcXor uint64
				rcCount := uint64(0)
				for rk, rv := range rc {
					if rk == "afterClusterTime" {
						continue
					}
					rcCount++
					reh := mix64(appStartHashString(0x6b6579, rk) ^ bits.RotateLeft64(hashMongoValue(appStartNextField(nextField, rk), rv, recTS, offsetsH), 19))
					rcSum += reh
					rcXor ^= reh
				}
				if rcCount == 0 {
					continue
				}
				count++
				rcValH := mix64(0x6d617031 ^ rcCount ^ mix64(rcSum) ^ bits.RotateLeft64(rcXor, 29))
				eh := mix64(appStartHashString(0x6b6579, k) ^ bits.RotateLeft64(rcValH, 19))
				sum += eh
				xor ^= eh
				continue
			}
		}
		count++
		eh := mix64(appStartHashString(0x6b6579, k) ^ bits.RotateLeft64(hashMongoValue(nextField, v, recTS, offsetsH), 19))
		sum += eh
		xor ^= eh
	}
	return mix64(0x6d617031 ^ count ^ mix64(sum) ^ bits.RotateLeft64(xor, 29))
}

func hashMongoValue(fieldName string, v any, recTS time.Time, offsetsH *uint64) uint64 {
	if s, isDate, isNum, ok := unwrapMongoScalar(v); ok {
		return hashAppStartScalar(fieldName, s, isDate, isNum, recTS, offsetsH)
	}
	switch x := v.(type) {
	case nil:
		return mix64(0x6e696c)
	case bool:
		if x {
			return mix64(0x6274727565)
		}
		return mix64(0x6266616c7365)
	case map[string]any:
		var sum, xor uint64
		for k, val := range x {
			eh := mix64(appStartHashString(0x6b6579, k) ^ bits.RotateLeft64(hashMongoValue(appStartNextField(fieldName, k), val, recTS, offsetsH), 19))
			sum += eh
			xor ^= eh
		}
		return mix64(0x6d617031 ^ uint64(len(x)) ^ mix64(sum) ^ bits.RotateLeft64(xor, 29))
	case []any:
		h := mix64(0x617272 ^ uint64(len(x)))
		for _, elem := range x {
			h = mix64(bits.RotateLeft64(h, 11) ^ hashMongoValue(fieldName, elem, recTS, offsetsH))
		}
		return h
	default:
		return mix64(0x6f74686572)
	}
}

func hashAppStartScalar(fieldName, val string, isDate, isNum bool, recTS time.Time, offsetsH *uint64) uint64 {
	if tag, tsSec, hasSec, layoutTag, erasable := classifyAppStartErasableTimestamp(fieldName, val, isDate, isNum); erasable {
		if !recTS.IsZero() && offsetsH != nil {
			*offsetsH = mix64(*offsetsH ^ appStartScalarRepFingerprint(fieldName, val, tag, tsSec, hasSec, layoutTag, recTS))
		}
		return mix64(0x74736572617365 ^ uint64(tag))
	}
	var seed uint64 = 0x737472
	if isDate {
		seed = 0x64617465
	} else if isNum {
		seed = 0x6e756d
	}
	return appStartHashString(seed, val)
}

// appStartScalarRepFingerprint fingerprints a time-erased scalar for
// recorded-side representative deduplication (seenRep) without affecting the
// symmetric shape hash. Genuine moving clock polls hash to their exact 1s
// offset or today-day offset (so 30,000 identical polls collapse to 1 rep),
// while static historical dates, far-from-clock epochs, or bare numeric IDs on
// non-time fields hash literally so distinct recordings are never dropped.
func appStartScalarRepFingerprint(fieldName, val string, tag byte, tsSec int64, hasSec bool, layoutTag uint8, recTS time.Time) uint64 {
	const maxClockOffSec = int64(dynamicval.MaxRelativeTimeOffset / time.Second)
	if hasSec {
		diffSec := tsSec - recTS.Unix()
		// Outside dynamicval.MaxRelativeTimeOffset, or a bare numeric epoch on
		// a non-time field name (which dynamicval rejects within 1m of recTS):
		// preserve exact literal identity so distinct IDs/values never collapse.
		if diffSec < -maxClockOffSec || diffSec > maxClockOffSec || (tag == 2 && !appStartLooksLikeTimeFieldName(fieldName)) {
			return appStartHashPair(0x6c69747473, fieldName, val, "")
		}
		return mix64(appStartHashString(0x6f6666736563, fieldName) ^ (uint64(tag) << 56) ^ (uint64(layoutTag) << 48) ^ uint64(diffSec))
	}
	// Date-only string: dynamicval accepts only "today" in some UTC offset
	// (-12h..+14h), so dayOff must lie in [-1, +1]. Static calendar dates
	// (e.g. "2020-01-01" vs "2021-05-05") fall outside [-1, +1] and hash
	// literally so distinct static dates are never deduplicated away.
	recDay := recTS.UTC().Unix() / 86400
	valDay := tsSec / 86400
	dayOff := valDay - recDay
	if dayOff < -1 || dayOff > 1 {
		return appStartHashPair(0x6c6974646174, fieldName, val, "")
	}
	return mix64(appStartHashString(0x6f6666646179, fieldName) ^ (uint64(tag) << 56) ^ (uint64(layoutTag) << 48) ^ uint64(dayOff+2))
}

// appStartIsExplicitIDFieldName reports whether fieldName clearly names a
// non-timestamp entity/account/numeric identifier (e.g. account_id, user_id,
// order_no, phone_number) so bare 10/13/16/19-digit numbers in that field are
// hashed literally into the shape key rather than time-erased.
func appStartIsExplicitIDFieldName(fieldName string) bool {
	if fieldName == "" || appStartLooksLikeTimeFieldName(fieldName) {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if low == "id" || low == "_id" || low == "no" || low == "number" || low == "phone" || low == "ssn" {
		return true
	}
	for _, suf := range []string{"_id", "_no", "_number", "_phone", "_ssn", "_key", "_code"} {
		if strings.HasSuffix(low, suf) {
			return true
		}
	}
	// CamelCase suffixes such as accountId, userId, orderNumber, phoneNumber.
	for _, suf := range []string{"Id", "ID", "No", "Number", "Phone"} {
		if len(fieldName) > len(suf) && strings.HasSuffix(fieldName, suf) {
			return true
		}
	}
	return false
}

// appStartLooksLikeTimeFieldName reports whether fieldName carries a common
// clock/timestamp/expiry cue (e.g. claimedAt, dirtyAt, created_at, timestamp,
// ts, since, until, expires, ttl, date, time, epoch).
func appStartLooksLikeTimeFieldName(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if low == "ts" || low == "at" || low == "now" || low == "exp" || low == "iat" || low == "nbf" || low == "ttl" {
		return true
	}
	for _, tok := range []string{
		"time", "date", "epoch", "stamp", "since", "until", "expir",
		"clock", "created", "updated", "modified", "deleted", "claimed",
		"dirty", "seen", "heartbeat", "deadline", "valid", "start", "end",
		"after", "before", "from", "when", "moment",
	} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	if strings.HasSuffix(low, "_at") || strings.HasSuffix(low, "_ts") ||
		(len(fieldName) > 2 && strings.HasSuffix(fieldName, "At")) ||
		(len(fieldName) > 2 && strings.HasSuffix(fieldName, "Ts")) ||
		(len(fieldName) > 2 && strings.HasSuffix(fieldName, "TS")) {
		return true
	}
	return false
}

// classifyAppStartErasableTimestamp reports whether a scalar value could be
// accepted as a KindTimestamp by dynamicval.MatchFieldValueVerdict. It is
// purely structural and symmetric across recorded and live sides so equal
// values and moving timestamps always hash to the same 8-byte shape key while
// non-time strings, words, auth tokens, ID-named fields, and ordinary numbers
// hash literally.
func classifyAppStartErasableTimestamp(fieldName, val string, isDate, isNum bool) (tag byte, tsSec int64, hasSec bool, layoutTag uint8, erasable bool) {
	if isDate {
		if t, err := time.Parse(time.RFC3339Nano, val); err == nil {
			return 1, t.Unix(), true, 0, true
		}
		return 1, 0, false, 0, true
	}
	if sec, ok := parseAppStartEpochRange(val); ok {
		if appStartIsExplicitIDFieldName(fieldName) {
			return 0, 0, false, 0, false
		}
		return 2, sec, true, uint8(len(val)), true
	}
	if isNum {
		return 0, 0, false, 0, false
	}
	if len(val) < 8 || len(val) > 96 {
		return 0, 0, false, 0, false
	}
	if sec, hasS, ltag, ok := parseAppStartDateTimeString(val); ok {
		return 3, sec, hasS, ltag, true
	}
	return 0, 0, false, 0, false
}

func parseAppStartEpochRange(s string) (int64, bool) {
	intPart := s
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		intPart = s[:dot]
		frac := s[dot+1:]
		if len(frac) == 0 || len(frac) > 9 {
			return 0, false
		}
		for i := 0; i < len(frac); i++ {
			if frac[i] < '0' || frac[i] > '9' {
				return 0, false
			}
		}
	}
	n := len(intPart)
	if n != 10 && n != 13 && n != 16 && n != 19 {
		return 0, false
	}
	for i := 0; i < n; i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil {
		return 0, false
	}
	// Accept Unix epochs in [2000-01-01 .. 2100-01-01].
	const minSec, maxSec int64 = 946684800, 4102444800
	switch n {
	case 10:
		if v >= minSec && v <= maxSec {
			return v, true
		}
	case 13:
		sec := v / 1000
		if sec >= minSec && sec <= maxSec {
			return sec, true
		}
	case 16:
		sec := v / 1000000
		if sec >= minSec && sec <= maxSec {
			return sec, true
		}
	case 19:
		sec := v / 1000000000
		if sec >= minSec && sec <= maxSec {
			return sec, true
		}
	}
	return 0, false
}

var appStartDateTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05 -0700 MST",
	"2006-01-02",
	"2006/01/02",
	"02/01/2006",
	"01/02/2006",
	"2006.01.02",
	"02.01.2006",
	"02-Jan-2006",
	"2006-Jan-02",
	http.TimeFormat,
	time.RFC1123,
	time.RFC1123Z,
	time.RFC822,
	time.RFC822Z,
}

func parseAppStartDateTimeString(s string) (int64, bool, uint8, bool) {
	// Fast O(1) rejection for ordinary non-date strings.
	digits := 0
	hasSep := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '-' || c == '/' || c == ':' || c == '.' || c == 'T' || c == ' ' {
			hasSep = true
		}
	}
	if digits < 4 {
		return 0, false, 0, false
	}
	if !hasSep {
		if len(s) == 8 && digits == 8 && (s[0] == '1' || s[0] == '2') {
			if t, err := time.Parse("20060102", s); err == nil {
				return t.Unix(), false, 1, true
			}
		}
		return 0, false, 0, false
	}
	for i, layout := range appStartDateTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			hasClock := strings.ContainsRune(layout, ':')
			return t.Unix(), hasClock, uint8(i + 2), true
		}
	}
	if t, hasHour, ok := dynamicval.ParseExtraDateForm(s); ok {
		return t.Unix(), hasHour, 250, true
	}
	return 0, false, 0, false
}

func appStartHashString(seed uint64, s string) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], seed)
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(s))
	return mix64(h.Sum64())
}

func appStartHashPair(seed uint64, a, b, c string) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], seed)
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(a))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(b))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(c))
	return mix64(h.Sum64())
}

func mix64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func extractRecordedAppStartKey(rec *models.Mock) (appStartBucketKey, bool) {
	if rec == nil {
		return appStartBucketKey{}, false
	}
	switch rec.Kind {
	case models.Mongo:
		if len(rec.Spec.MongoRequests) != 1 {
			return appStartBucketKey{}, false
		}
		// Fail closed when the recorded MongoDB mock carries an authenticated user
		// login: MockMismatchReport does not carry the live MongoDB connection user,
		// so two distinct authenticated logins on the same $db must never collide.
		if appStartMongoRecordedUser(rec.Spec.Metadata) != "" {
			return appStartBucketKey{}, false
		}
		switch msg := rec.Spec.MongoRequests[0].Message.(type) {
		case *models.MongoOpMessage:
			if msg == nil {
				return appStartBucketKey{}, false
			}
			for _, section := range msg.Sections {
				if !strings.HasPrefix(section, "{ SectionSingle msg:") {
					continue
				}
				payload, ok := extractMongoSectionSingle(section)
				if !ok {
					return appStartBucketKey{}, false
				}
				op, coll, ok := extractMongoOpCollFromJSON(payload)
				if !ok {
					recMap, okFull := extractRecordedMongoCanonical(rec.Spec.MongoRequests)
					if !okFull {
						return appStartBucketKey{}, false
					}
					recCmd, okCmd := recMap["cmd"].(map[string]any)
					if !okCmd {
						return appStartBucketKey{}, false
					}
					op, coll = extractMongoOpAndCollection(recCmd)
				}
				if op == "" || coll == "" || coll == "$cmd" {
					return appStartBucketKey{}, false
				}
				return appStartBucketKey{key1: op, key2: coll}, true
			}
			return appStartBucketKey{}, false
		case *models.MongoOpQuery:
			if msg == nil || msg.FullCollectionName == "" || strings.HasSuffix(msg.FullCollectionName, ".$cmd") {
				return appStartBucketKey{}, false
			}
			return appStartBucketKey{key1: "$query", key2: msg.FullCollectionName}, true
		default:
			return appStartBucketKey{}, false
		}
	case models.HTTP:
		if rec.Spec.HTTPReq == nil {
			return appStartBucketKey{}, false
		}
		method := strings.ToUpper(strings.TrimSpace(string(rec.Spec.HTTPReq.Method)))
		path, ok := extractAppStartURLPath(rec.Spec.HTTPReq.URL)
		if method == "" || !ok {
			return appStartBucketKey{}, false
		}
		return appStartBucketKey{key1: method, key2: path}, true
	case models.HTTP2:
		if rec.Spec.HTTP2Req == nil {
			return appStartBucketKey{}, false
		}
		method := strings.ToUpper(strings.TrimSpace(string(rec.Spec.HTTP2Req.Method)))
		path, ok := extractAppStartURLPath(rec.Spec.HTTP2Req.URL)
		if method == "" || !ok {
			return appStartBucketKey{}, false
		}
		return appStartBucketKey{key1: method, key2: path}, true
	default:
		return appStartBucketKey{}, false
	}
}

func (m *MockManager) parseRecordedAppStart(rec *models.Mock) *parsedRecAppStart {
	if rec == nil {
		return &parsedRecAppStart{}
	}
	m.appStartRecParses.Add(1)
	switch rec.Kind {
	case models.Mongo:
		if len(rec.Spec.MongoRequests) == 0 || appStartMongoRecordedUser(rec.Spec.Metadata) != "" {
			return &parsedRecAppStart{}
		}
		recMap, ok := extractRecordedMongoCanonical(rec.Spec.MongoRequests)
		if !ok {
			return &parsedRecAppStart{}
		}
		if recCmd, hasCmd := recMap["cmd"].(map[string]any); hasCmd {
			recClean := cleanMongoCommandMap(recCmd)
			recDB, _ := recClean["$db"].(string)
			recOp, recColl := extractMongoOpAndCollection(recClean)
			if recDB == "" || recOp == "" || recColl == "" || recColl == "$cmd" {
				return &parsedRecAppStart{}
			}
			return &parsedRecAppStart{
				ok:         true,
				mongoOpMsg: true,
				mongoDB:    recDB,
				mongoOp:    recOp,
				mongoColl:  recColl,
				mongoClean: recClean,
				mongoDocs:  recMap["docs"],
				mongoSeqs:  recMap["seqs"],
			}
		}
		if recFull, hasColl := recMap["collection"].(string); hasColl {
			if recFull == "" || strings.HasSuffix(recFull, ".$cmd") {
				return &parsedRecAppStart{}
			}
			return &parsedRecAppStart{
				ok:            true,
				mongoOpMsg:    false,
				mongoFullColl: recFull,
				mongoClean:    cleanMongoCommandMap(asMap(recMap["query"])),
			}
		}
		return &parsedRecAppStart{}

	case models.HTTP:
		if rec.Spec.HTTPReq == nil {
			return &parsedRecAppStart{}
		}
		return parseRecordedHTTPFields(
			string(rec.Spec.HTTPReq.Method),
			rec.Spec.HTTPReq.URL,
			rec.Spec.HTTPReq.Header,
			rec.Spec.HTTPReq.Body,
		)

	case models.HTTP2:
		if rec.Spec.HTTP2Req == nil {
			return &parsedRecAppStart{}
		}
		return parseRecordedHTTPFields(
			string(rec.Spec.HTTP2Req.Method),
			rec.Spec.HTTP2Req.URL,
			rec.Spec.HTTP2Req.Headers,
			rec.Spec.HTTP2Req.Body,
		)

	default:
		return &parsedRecAppStart{}
	}
}

func parseRecordedHTTPFields(method, rawURL string, headers map[string]string, body string) *parsedRecAppStart {
	ru, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return &parsedRecAppStart{}
	}
	trimmedBody := strings.TrimSpace(body)
	var bodyJSON any
	var bodyJSONOK bool
	if trimmedBody != "" {
		bodyJSON, bodyJSONOK = decodeJSONUseNumber([]byte(trimmedBody))
	}
	return &parsedRecAppStart{
		ok:             true,
		httpMethod:     strings.ToUpper(strings.TrimSpace(method)),
		httpPath:       ru.Path,
		httpQuery:      ru.Query(),
		httpAuth:       collectAppStartLoginHeaders(headers),
		httpBody:       trimmedBody,
		httpBodyJSON:   bodyJSON,
		httpBodyJSONOK: bodyJSONOK,
	}
}

func appStartParsedMatches(live *parsedLiveAppStartMiss, rec *models.Mock, recParsed *parsedRecAppStart, liveNow time.Time) bool {
	if live == nil || rec == nil || recParsed == nil || !recParsed.ok {
		return false
	}
	opts := dynamicval.Options{
		RecordedAt: rec.Spec.ReqTimestampMock,
		Now:        liveNow,
	}
	switch live.kind {
	case models.Mongo:
		if live.mongoOpMsg != recParsed.mongoOpMsg {
			return false
		}
		if live.mongoOpMsg {
			if live.mongoDB != recParsed.mongoDB || live.mongoOp != recParsed.mongoOp || live.mongoColl != recParsed.mongoColl {
				return false
			}
			if !mongoValuesMatchWithClock("", recParsed.mongoClean, live.mongoClean, opts) {
				return false
			}
			if !mongoOptionalSectionMatches("docs", recParsed.mongoDocs, live.mongoDocs, opts) {
				return false
			}
			return mongoOptionalSectionMatches("seqs", recParsed.mongoSeqs, live.mongoSeqs, opts)
		}
		if live.mongoFullColl != recParsed.mongoFullColl {
			return false
		}
		return mongoValuesMatchWithClock("", recParsed.mongoClean, live.mongoClean, opts)

	case models.HTTP, models.HTTP2:
		if live.httpMethod != recParsed.httpMethod || live.httpPath != recParsed.httpPath {
			return false
		}
		if !httpAuthMapsEqual(live.httpAuth, recParsed.httpAuth) {
			return false
		}
		if !httpQueryValuesMatch(live.httpQuery, recParsed.httpQuery, opts) {
			return false
		}
		return httpParsedBodiesMatch(live, recParsed, opts)

	default:
		return false
	}
}

func appStartBackgroundKind(protocol string) (models.Kind, bool) {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "mongodb", "mongo":
		return models.Mongo, true
	case "http":
		return models.HTTP, true
	case "http/2", "http2":
		return models.HTTP2, true
	default:
		return "", false
	}
}

func appStartMockDestination(rec *models.Mock) string {
	if rec == nil {
		return ""
	}
	for _, k := range []string{"destAddr", "destination", "host"} {
		if v := strings.TrimSpace(rec.Spec.Metadata[k]); v != "" {
			return v
		}
	}
	if rec.Spec.HTTPReq != nil {
		for k, v := range rec.Spec.HTTPReq.Header {
			if strings.EqualFold(k, "Host") && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		if u, err := url.Parse(strings.TrimSpace(rec.Spec.HTTPReq.URL)); err == nil && u.Host != "" {
			return u.Host
		}
	}
	if rec.Spec.HTTP2Req != nil && strings.TrimSpace(rec.Spec.HTTP2Req.Authority) != "" {
		return strings.TrimSpace(rec.Spec.HTTP2Req.Authority)
	}
	return ""
}

func sameAppStartDestinationNormalized(na, nb string) bool {
	if na == "" || nb == "" {
		return true
	}
	if na == nb {
		return true
	}
	ha, pa, errA := net.SplitHostPort(na)
	hb, pb, errB := net.SplitHostPort(nb)
	if errA == nil && errB == nil && pa == pb {
		return isLoopbackHost(ha) && isLoopbackHost(hb)
	}
	return false
}

func normalizeAppStartDest(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			s = u.Host
		}
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func isLoopbackHost(h string) bool {
	h = strings.Trim(strings.ToLower(strings.TrimSpace(h)), "[]")
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

var appStartMongoWireMetaKeys = map[string]struct{}{
	"$clusterTime":     {},
	"lsid":             {},
	"$readPreference":  {},
	"$client":          {},
	"maxTimeMS":        {},
	"txnNumber":        {},
	"startTransaction": {},
	"autocommit":       {},
}

func appStartMongoRecordedUser(meta map[string]string) string {
	for _, k := range []string{"user", "username", "authUser"} {
		if v := strings.TrimSpace(meta[k]); v != "" {
			return v
		}
	}
	return ""
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func mongoOptionalSectionMatches(fieldPath string, recVal, liveVal any, opts dynamicval.Options) bool {
	if recVal == nil && liveVal == nil {
		return true
	}
	if recVal == nil || liveVal == nil {
		return false
	}
	return mongoValuesMatchWithClock(fieldPath, recVal, liveVal, opts)
}

func decodeJSONUseNumber(b []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

func extractRecordedMongoCanonical(reqs []models.MongoRequest) (map[string]any, bool) {
	if len(reqs) != 1 {
		return nil, false
	}
	switch msg := reqs[0].Message.(type) {
	case *models.MongoOpMessage:
		if msg == nil {
			return nil, false
		}
		out := make(map[string]any, 2)
		var seqs map[string]any
		var seqIDs []string
		for _, section := range msg.Sections {
			switch {
			case strings.HasPrefix(section, "{ SectionSingle msg:"):
				payload, ok := extractMongoSectionSingle(section)
				if !ok {
					return nil, false
				}
				v, ok := decodeJSONUseNumber([]byte(payload))
				if !ok {
					return nil, false
				}
				cmd, ok := v.(map[string]any)
				if !ok {
					return nil, false
				}
				out["cmd"] = cmd
			case strings.HasPrefix(section, "{ SectionSingle identifier:"):
				id, docs, ok := extractMongoSectionSequence(section)
				if !ok {
					return nil, false
				}
				if seqs == nil {
					seqs = map[string]any{}
				}
				seqs[id] = docs
				seqIDs = append(seqIDs, id)
			}
		}
		if _, ok := out["cmd"]; !ok {
			return nil, false
		}
		if len(seqIDs) == 1 {
			out["docs"] = seqs[seqIDs[0]]
		} else if len(seqIDs) > 1 {
			out["seqs"] = seqs
		}
		return out, true
	case *models.MongoOpQuery:
		if msg == nil {
			return nil, false
		}
		q, ok := decodeJSONUseNumber([]byte(msg.Query))
		if !ok {
			return nil, false
		}
		return map[string]any{
			"collection": msg.FullCollectionName,
			"query":      q,
		}, true
	default:
		return nil, false
	}
}

func extractMongoSectionSingle(section string) (string, bool) {
	const prefix = "{ SectionSingle msg:"
	const suffix = "}"
	if !strings.HasPrefix(section, prefix) || !strings.HasSuffix(section, suffix) {
		return "", false
	}
	body := strings.TrimSpace(section[len(prefix) : len(section)-len(suffix)])
	return body, body != ""
}

func extractMongoSectionSequence(section string) (string, []any, bool) {
	const prefix = "{ SectionSingle identifier:"
	const marker = ", msgs: ["
	const suffix = "] }"
	if !strings.HasPrefix(section, prefix) || !strings.HasSuffix(section, suffix) {
		return "", nil, false
	}
	rest := section[len(prefix) : len(section)-len(suffix)]
	id, rawMsgs, found := strings.Cut(rest, marker)
	if !found {
		return "", nil, false
	}
	id = strings.TrimSpace(id)
	rawMsgs = strings.TrimSpace(rawMsgs)
	if rawMsgs == "" {
		return id, nil, true
	}
	v, ok := decodeJSONUseNumber([]byte("[" + rawMsgs + "]"))
	if !ok {
		return "", nil, false
	}
	arr, ok := v.([]any)
	return id, arr, ok
}

func cleanMongoCommandMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	_, hasStartTx := in["startTransaction"]
	_, hasAutocommit := in["autocommit"]
	isTxStmt := hasStartTx || hasAutocommit
	for k, v := range in {
		if _, skip := appStartMongoWireMetaKeys[k]; skip {
			continue
		}
		if k == "readConcern" {
			if isTxStmt {
				continue
			}
			if rc, ok := v.(map[string]any); ok {
				rcCopy := make(map[string]any, len(rc))
				for rk, rv := range rc {
					if rk == "afterClusterTime" {
						continue
					}
					rcCopy[rk] = rv
				}
				if len(rcCopy) == 0 {
					continue
				}
				out[k] = rcCopy
				continue
			}
		}
		out[k] = v
	}
	return out
}

var appStartMongoCommands = []string{
	"findAndModify", "aggregate", "mapReduce", "explain",
	"find", "insert", "update", "delete", "count", "distinct",
	"createIndexes", "dropIndexes", "listIndexes", "listCollections",
	"create", "drop", "bulkWrite",
}

var appStartMongoCommandPriority = func() map[string]int {
	m := make(map[string]int, len(appStartMongoCommands))
	for i, op := range appStartMongoCommands {
		m[op] = i
	}
	return m
}()

func extractMongoOpAndCollection(cmd map[string]any) (string, string) {
	for _, op := range appStartMongoCommands {
		if v, ok := cmd[op]; ok {
			if coll, ok := v.(string); ok && coll != "" {
				return op, coll
			}
		}
	}
	return "", ""
}

// extractMongoOpCollFromJSON extracts the top-level MongoDB command and
// collection string from an OP_MSG JSON document without allocating maps or
// decoding nested subdocuments. Respects appStartMongoCommands priority order.
func extractMongoOpCollFromJSON(raw string) (string, string, bool) {
	n := len(raw)
	pos := skipJSONSpaces(raw, 0)
	if pos >= n || raw[pos] != '{' {
		return "", "", false
	}
	pos++
	bestOp, bestColl := "", ""
	bestPrio := -1
	for {
		pos = skipJSONSpaces(raw, pos)
		if pos >= n {
			return "", "", false
		}
		if raw[pos] == '}' {
			return bestOp, bestColl, bestOp != ""
		}
		if raw[pos] == ',' {
			pos = skipJSONSpaces(raw, pos+1)
			if pos >= n {
				return "", "", false
			}
		}
		if raw[pos] != '"' {
			return "", "", false
		}
		key, nextPos, ok := scanJSONStringValue(raw, pos)
		if !ok {
			return "", "", false
		}
		pos = skipJSONSpaces(raw, nextPos)
		if pos >= n || raw[pos] != ':' {
			return "", "", false
		}
		pos = skipJSONSpaces(raw, pos+1)
		if pos >= n {
			return "", "", false
		}
		if prio, isCmd := appStartMongoCommandPriority[key]; isCmd && raw[pos] == '"' {
			val, vNext, ok := scanJSONStringValue(raw, pos)
			if !ok {
				return "", "", false
			}
			if val != "" && (bestPrio < 0 || prio < bestPrio) {
				bestOp, bestColl, bestPrio = key, val, prio
				if bestPrio == 0 {
					return bestOp, bestColl, true
				}
			}
			pos = vNext
			continue
		}
		vNext, ok := skipJSONValue(raw, pos)
		if !ok {
			return "", "", false
		}
		pos = vNext
	}
}

func skipJSONSpaces(s string, pos int) int {
	for pos < len(s) {
		switch s[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func scanJSONStringValue(s string, start int) (string, int, bool) {
	if start >= len(s) || s[start] != '"' {
		return "", start, false
	}
	hasEscape := false
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			hasEscape = true
			i++
			if i >= len(s) {
				return "", start, false
			}
		case '"':
			if !hasEscape {
				return s[start+1 : i], i + 1, true
			}
			u, err := strconv.Unquote(s[start : i+1])
			if err != nil {
				return "", start, false
			}
			return u, i + 1, true
		}
	}
	return "", start, false
}

func skipJSONValue(s string, pos int) (int, bool) {
	if pos >= len(s) {
		return pos, false
	}
	switch s[pos] {
	case '"':
		for i := pos + 1; i < len(s); i++ {
			switch s[i] {
			case '\\':
				i++
				if i >= len(s) {
					return pos, false
				}
			case '"':
				return i + 1, true
			}
		}
		return pos, false
	case '{', '[':
		depth := 0
		inStr := false
		for i := pos; i < len(s); i++ {
			c := s[i]
			if inStr {
				if c == '\\' {
					i++
					if i >= len(s) {
						return pos, false
					}
					continue
				}
				if c == '"' {
					inStr = false
				}
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return pos, false
	default:
		i := pos
		for i < len(s) {
			switch s[i] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				if i == pos {
					return pos, false
				}
				return i, true
			default:
				i++
			}
		}
		return i, i > pos
	}
}

func extractAppStartURLPath(rawURL string) (string, bool) {
	s := strings.TrimSpace(rawURL)
	if strings.IndexByte(s, '%') >= 0 {
		u, err := url.Parse(s)
		if err != nil {
			return "", false
		}
		return u.Path, true
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if idx := strings.Index(s, "://"); idx >= 0 {
		rest := s[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return rest[slash:], true
		}
		return "", true
	}
	return s, true
}

// appStartNextField propagates the enclosing domain field name across
// MongoDB query/update operators (e.g. claimedAt.$lte -> "claimedAt",
// update.$set.claimedAt -> "claimedAt") while replacing it whenever a
// non-operator field name is entered (e.g. account_id -> "account_id").
func appStartNextField(curField, key string) string {
	if strings.HasPrefix(key, "$") {
		return curField
	}
	return key
}

func mongoValuesMatchWithClock(fieldName string, recVal, liveVal any, opts dynamicval.Options) bool {
	recStr, recIsDate, recIsNum, okRec := unwrapMongoScalar(recVal)
	liveStr, liveIsDate, liveIsNum, okLive := unwrapMongoScalar(liveVal)
	if okRec || okLive {
		if !okRec || !okLive {
			return false
		}
		if recIsDate != liveIsDate || recIsNum != liveIsNum {
			return false
		}
		if recStr == liveStr {
			return true
		}
		return appStartTimeDriftMatches(fieldName, recStr, liveStr, opts)
	}
	switch va := recVal.(type) {
	case nil:
		return liveVal == nil
	case bool:
		vb, ok := liveVal.(bool)
		return ok && va == vb
	case map[string]any:
		vb, ok := liveVal.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, av := range va {
			bv, exists := vb[k]
			if !exists {
				return false
			}
			if !mongoValuesMatchWithClock(appStartNextField(fieldName, k), av, bv, opts) {
				return false
			}
		}
		return true
	case []any:
		vb, ok := liveVal.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !mongoValuesMatchWithClock(fieldName, va[i], vb[i], opts) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// appStartTimeDriftMatches delegates differing scalar values strictly to the
// shared dynamicval judge and accepts ONLY a measured timestamp (KindTimestamp).
// Non-time numbers (e.g. 10-digit account_id/phone/tenant_id), words, UUIDs,
// and static historical dates are rejected.
func appStartTimeDriftMatches(fieldName, recStr, liveStr string, opts dynamicval.Options) bool {
	if recStr == liveStr {
		return true
	}
	if opts.RecordedAt.IsZero() {
		return false
	}
	v, kind, _ := dynamicval.MatchFieldValueVerdict(fieldName, recStr, liveStr, opts)
	return v == dynamicval.VerdictAppMinted && kind == dynamicval.KindTimestamp
}

// unwrapMongoScalar normalizes JSON scalars and Mongo Extended JSON scalar
// wrappers ($numberInt, $numberLong, $numberDouble, $numberDecimal, $date)
// into a canonical string plus type flags so the shared dynamicval judge can
// evaluate time drift without field-blind numeric heuristics.
func unwrapMongoScalar(v any) (val string, isDate bool, isNum bool, ok bool) {
	switch x := v.(type) {
	case string:
		return x, false, false, true
	case json.Number:
		return normalizeJSONNumber(x), false, true, true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), false, true, true
	case int64:
		return strconv.FormatInt(x, 10), false, true, true
	case map[string]any:
		if len(x) != 1 {
			return "", false, false, false
		}
		if rawDate, has := x["$date"]; has {
			iso, parsed := extractMongoDateRFC3339(rawDate)
			if !parsed {
				return "", false, false, false
			}
			return iso, true, false, true
		}
		for _, nk := range []string{"$numberInt", "$numberLong", "$numberDouble", "$numberDecimal"} {
			if raw, has := x[nk]; has {
				switch s := raw.(type) {
				case string:
					return normalizeJSONNumber(json.Number(strings.TrimSpace(s))), false, true, true
				case json.Number:
					return normalizeJSONNumber(s), false, true, true
				case float64:
					return strconv.FormatFloat(s, 'g', -1, 64), false, true, true
				}
			}
		}
	}
	return "", false, false, false
}

func normalizeJSONNumber(n json.Number) string {
	s := strings.TrimSpace(n.String())
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return strconv.FormatInt(i, 10)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return s
}

func extractMongoDateRFC3339(raw any) (string, bool) {
	switch d := raw.(type) {
	case string:
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(d))
		if err != nil {
			return "", false
		}
		return t.UTC().Format(time.RFC3339Nano), true
	case json.Number:
		ms, err := d.Int64()
		if err != nil {
			return "", false
		}
		return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), true
	case float64:
		return time.UnixMilli(int64(d)).UTC().Format(time.RFC3339Nano), true
	case map[string]any:
		if len(d) == 1 {
			if nl, has := d["$numberLong"]; has {
				switch v := nl.(type) {
				case string:
					ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
					if err != nil {
						return "", false
					}
					return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), true
				case json.Number:
					ms, err := v.Int64()
					if err != nil {
						return "", false
					}
					return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), true
				}
			}
		}
	}
	return "", false
}

func isAppStartCredentialHeader(lowerKey string) bool {
	switch lowerKey {
	case "authorization", "proxy-authorization", "cookie",
		"x-api-key", "api-key", "x-auth-token", "x-access-token",
		"x-amz-security-token", "x-amz-credential":
		return true
	}
	return false
}

func isAppStartLoginOrCredHeader(lowerKey string) bool {
	return models.IsLoginWallHeader(lowerKey) || isAppStartCredentialHeader(lowerKey)
}

func parseHTTPMismatchSummary(summary string) (method, target string, ok bool) {
	s := strings.TrimSpace(summary)
	m, rest, found := strings.Cut(s, " ")
	if !found {
		return "", "", false
	}
	m = strings.TrimSpace(m)
	rest = strings.TrimSpace(rest)
	if m == "" || rest == "" {
		return "", "", false
	}
	if idx := strings.IndexByte(rest, ' '); idx >= 0 {
		rest = rest[:idx]
	}
	return m, rest, true
}

func httpQueryValuesMatch(lq, rq url.Values, opts dynamicval.Options) bool {
	if len(lq) != len(rq) {
		return false
	}
	for k, lv := range lq {
		rv, exists := rq[k]
		if !exists || len(lv) != len(rv) {
			return false
		}
		for i := range lv {
			if lv[i] == rv[i] {
				continue
			}
			if appStartTimeDriftMatches(k, rv[i], lv[i], opts) {
				continue
			}
			return false
		}
	}
	return true
}

func httpAuthMapsEqual(liveNorm, recNorm map[string]string) bool {
	if len(recNorm) != len(liveNorm) {
		return false
	}
	for lk, rv := range recNorm {
		lv, exists := liveNorm[lk]
		if !exists || rv != lv {
			return false
		}
	}
	return true
}

func collectAppStartLoginHeaders(h map[string]string) map[string]string {
	var out map[string]string
	for k, v := range h {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isAppStartLoginOrCredHeader(lk) {
			continue
		}
		val := strings.TrimSpace(v)
		if models.IsLoginWallHeader(lk) {
			val = models.NormalizeLoginWallValue(lk, val)
		}
		if out == nil {
			out = make(map[string]string, 4)
		}
		out[lk] = val
	}
	return out
}

func extractLiveHTTPHeaders(r *models.MockMismatchReport) (map[string]string, bool) {
	if r == nil {
		return nil, false
	}
	raw := strings.TrimSpace(r.ReceivedReq)
	if raw == "" {
		return nil, false
	}
	if strings.HasPrefix(raw, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err == nil {
			if hm, ok := obj["header"].(map[string]any); ok {
				out := make(map[string]string, len(hm))
				for k, v := range hm {
					if s, ok := v.(string); ok {
						out[k] = s
					}
				}
				return out, true
			}
			if hm, ok := obj["headers"].(map[string]any); ok {
				out := make(map[string]string, len(hm))
				for k, v := range hm {
					if s, ok := v.(string); ok {
						out[k] = s
					}
				}
				return out, true
			}
		}
		return nil, false
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	head, _, _ := strings.Cut(norm, "\n\n")
	lines := strings.Split(head, "\n")
	if len(lines) == 0 {
		return nil, false
	}
	out := make(map[string]string)
	sawRequestOrHeader := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if i == 0 && strings.Contains(trimmed, " HTTP/") {
			sawRequestOrHeader = true
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		sawRequestOrHeader = true
		out[http.CanonicalHeaderKey(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out, sawRequestOrHeader
}

func extractLiveHTTPBody(r *models.MockMismatchReport) string {
	if r == nil {
		return ""
	}
	if mb := strings.TrimSpace(r.MatchBody); mb != "" {
		return mb
	}
	raw := strings.TrimSpace(r.ReceivedReq)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err == nil {
			if b, ok := obj["body"].(string); ok {
				return strings.TrimSpace(b)
			}
		}
		return ""
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if _, body, hasBody := strings.Cut(norm, "\n\n"); hasBody {
		return strings.TrimSpace(body)
	}
	return ""
}

func httpParsedBodiesMatch(live *parsedLiveAppStartMiss, rec *parsedRecAppStart, opts dynamicval.Options) bool {
	if rec.httpBody == "" {
		return live.httpBody == ""
	}
	if live.httpBody == "" {
		return false
	}
	if live.httpBody == rec.httpBody {
		return true
	}
	if rec.httpBodyJSONOK && live.httpBodyJSONOK {
		return mongoValuesMatchWithClock("", rec.httpBodyJSON, live.httpBodyJSON, opts)
	}
	return false
}
