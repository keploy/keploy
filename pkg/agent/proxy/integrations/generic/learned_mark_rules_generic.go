package generic

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

// genericPIIMaskedFieldNames extracts any explicit lowercase field/kind names
// declared in Spec.Metadata["keployPIIFields"] (e.g. "phone: generic" -> "phone",
// "email: body.email" -> "email", "body.email") and any non-boolean field list
// in Spec.Metadata["keployPIINoise"] (e.g. "email").
func genericPIIMaskedFieldNames(m *models.Mock) map[string]bool {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return nil
	}
	var out map[string]bool
	addRaw := func(raw string, skipBool bool) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if skipBool {
			switch strings.ToLower(raw) {
			case "0", "1", "true", "false":
				return
			}
		}
		if out == nil {
			out = make(map[string]bool, 4)
		}
		for _, part := range strings.Split(raw, ",") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			if colon := strings.IndexByte(p, ':'); colon > 0 {
				kind := strings.ToLower(strings.TrimSpace(p[:colon]))
				path := strings.ToLower(strings.TrimSpace(p[colon+1:]))
				if kind != "" {
					out[kind] = true
				}
				if path != "" && path != "generic" && path != "tds" && path != "mssql" && path != "sqlserver" {
					out[path] = true
					if dot := strings.LastIndexByte(path, '.'); dot >= 0 && dot+1 < len(path) {
						out[path[dot+1:]] = true
					}
				}
			} else {
				lp := strings.ToLower(p)
				out[lp] = true
				if dot := strings.LastIndexByte(lp, '.'); dot >= 0 && dot+1 < len(lp) {
					out[lp[dot+1:]] = true
				}
			}
		}
	}
	addRaw(m.Spec.Metadata[mocknoise.PIIFieldsMetadataKey], false)
	addRaw(m.Spec.Metadata[mocknoise.PIINoiseMetadataKey], true)
	return out
}

func genericValueMatchesDeclaredPIIKind(val string, piiNames map[string]bool) bool {
	if val == "" || len(piiNames) == 0 {
		return false
	}
	if piiNames["email"] {
		if at := strings.IndexByte(val, '@'); at > 0 && at+1 < len(val) && strings.IndexByte(val[at+1:], '.') > 0 && !strings.ContainsAny(val, " \t\r\n") {
			return true
		}
	}
	if piiNames["phone"] {
		digits := 0
		ok := true
		for i := 0; i < len(val); i++ {
			c := val[i]
			switch {
			case c >= '0' && c <= '9':
				digits++
			case c == '+' || c == '-' || c == '(' || c == ')' || c == '.' || c == ' ':
			default:
				ok = false
			}
			if !ok {
				break
			}
		}
		if ok && digits >= 7 && digits <= 15 {
			return true
		}
	}
	if piiNames["ssn"] && len(val) == 11 && val[3] == '-' && val[6] == '-' {
		allD := true
		for _, i := range []int{0, 1, 2, 4, 5, 7, 8, 9, 10} {
			if val[i] < '0' || val[i] > '9' {
				allD = false
				break
			}
		}
		if allD {
			return true
		}
	}
	return false
}

func genericFieldMatchesPIINames(field string, piiNames map[string]bool) bool {
	if field == "" || len(piiNames) == 0 {
		return false
	}
	lf := strings.ToLower(strings.TrimSpace(field))
	if piiNames[lf] {
		return true
	}
	if dot := strings.LastIndexByte(lf, '.'); dot >= 0 && dot+1 < len(lf) {
		if piiNames[lf[dot+1:]] {
			return true
		}
	}
	if eq := strings.LastIndexByte(lf, ':'); eq >= 0 && eq+1 < len(lf) {
		if piiNames[lf[eq+1:]] {
			return true
		}
	}
	return false
}

func extractMockTDSFieldAliases(m *models.Mock) (paramToCol map[string]string, litToCol map[string]string) {
	if m == nil || len(m.Spec.GenericRequests) == 0 {
		return nil, nil
	}
	raw, okRaw := mockRecordedRawBounded(m)
	if !okRaw || len(raw) < 8 {
		return nil, nil
	}
	pktType, payload, ok := reassembleTDSPacket(raw)
	if !ok {
		return nil, nil
	}
	var sqlText string
	switch pktType {
	case 0x03:
		rpc, okRPC := parseTDSRPCRequest(payload)
		if !okRPC {
			return nil, nil
		}
		var decl string
		startIdx := 0
		switch rpc.procID {
		case 10:
			startIdx = 2
			if len(rpc.params) > 0 && !rpc.params[0].isNull {
				sqlText = rpc.params[0].val
			}
			if len(rpc.params) > 1 && !rpc.params[1].isNull {
				decl = rpc.params[1].val
			}
		case 11, 13:
			startIdx = 3
			if len(rpc.params) > 1 && !rpc.params[1].isNull {
				decl = rpc.params[1].val
			}
			if len(rpc.params) > 2 && !rpc.params[2].isNull {
				sqlText = rpc.params[2].val
			}
		default:
			return nil, nil
		}
		if sqlText == "" {
			return nil, nil
		}
		toks, okTok := tokenizeTDSSQL(normalizeTDSSQLForMatch(sqlText))
		if !okTok {
			return nil, nil
		}
		pCols, _ := extractTDSSQLParamColumnMap(toks)
		if len(pCols) == 0 {
			return nil, nil
		}
		declNames := parseTDSParamDeclNames(decl)
		paramToCol = make(map[string]string, len(pCols)*2)
		for k, col := range pCols {
			lc := strings.ToLower(col)
			paramToCol[k] = lc
			paramToCol["@"+k] = lc
		}
		for i := startIdx; i < len(rpc.params); i++ {
			p := rpc.params[i]
			pKey := strings.ToLower(strings.TrimPrefix(p.name, "@"))
			if pKey == "" && i-startIdx < len(declNames) {
				pKey = strings.ToLower(strings.TrimPrefix(declNames[i-startIdx], "@"))
			}
			if col := pCols[pKey]; col != "" {
				paramToCol[fmt.Sprintf("%d", i)] = strings.ToLower(col)
			}
		}
		return paramToCol, nil
	case 0x01:
		sqlText = extractTDSSQLTextFromPayload(payload)
		if sqlText == "" {
			return nil, nil
		}
		toks, okTok := tokenizeTDSSQL(normalizeTDSSQLForMatch(sqlText))
		if !okTok {
			return nil, nil
		}
		_, tokCols := extractTDSSQLParamColumnMap(toks)
		if len(tokCols) == 0 {
			return nil, nil
		}
		litToCol = make(map[string]string, len(tokCols))
		idx := 0
		for i, tok := range toks {
			switch tok.kind {
			case tdsSQLTokString:
				if col := tokCols[i]; col != "" {
					litToCol[fmt.Sprintf("lit.%d", idx)] = strings.ToLower(col)
				}
				idx++
			case tdsSQLTokWord:
				if strings.EqualFold(tok.text, "NULL") {
					idx++
				} else if isTDSSQLNumericLiteral(tok.text) {
					if col := tokCols[i]; col != "" {
						litToCol[fmt.Sprintf("lit.%d", idx)] = strings.ToLower(col)
					}
					idx++
				}
			}
		}
		return nil, litToCol
	}
	return nil, nil
}

// genericLearnedMarksOf maps a Generic/SQL Server recording's learned noise
// marks (m.Spec.ReqBodyNoise) onto the field names emitted by
// extractGenericClearEntriesFromMock so Rules 1 to 5 run through the shared
// integrations.FilterByLearnedMarkPrecedenceWithRule5 helper. Secret-only
// Mock.Noise (^...$) patterns are masks (handled via mocknoise), never learned
// marks.
func genericLearnedMarksOf(m *models.Mock) map[string][]string {
	if m == nil || len(m.Spec.ReqBodyNoise) == 0 {
		return nil
	}
	paramToCol, litToCol := extractMockTDSFieldAliases(m)
	out := make(map[string][]string, len(m.Spec.ReqBodyNoise)*2)
	addMark := func(key string, vals []string) {
		if key == "" {
			return
		}
		if vals == nil {
			if _, exists := out[key]; !exists {
				out[key] = nil
			}
			return
		}
		out[key] = append(out[key], vals...)
	}
	for k, vals := range m.Spec.ReqBodyNoise {
		if k == "" {
			continue
		}
		addMark(k, vals)
		lk := strings.ToLower(k)
		if lk != k {
			addMark(lk, vals)
		}
		if strings.HasPrefix(lk, "body.") && len(lk) > len("body.") {
			bare := lk[len("body."):]
			addMark(bare, vals)
		} else if strings.HasPrefix(lk, "kv.") && len(lk) > len("kv.") {
			bare := lk[len("kv."):]
			addMark(bare, vals)
		} else if strings.HasPrefix(lk, "tds.param.") && len(lk) > len("tds.param.") {
			bare := lk[len("tds.param."):]
			addMark(bare, vals)
			noAt := strings.TrimPrefix(bare, "@")
			if noAt != bare && noAt != "" {
				addMark(noAt, vals)
			}
			if col := paramToCol[bare]; col != "" {
				addMark("body."+col, vals)
				addMark(col, vals)
			} else if col := paramToCol[noAt]; col != "" {
				addMark("body."+col, vals)
				addMark(col, vals)
			}
		} else if strings.HasPrefix(lk, "lit.") {
			if col := litToCol[lk]; col != "" {
				addMark("body."+col, vals)
				addMark(col, vals)
			}
		} else {
			addMark("body."+lk, vals)
			if col := paramToCol[lk]; col != "" {
				addMark("body."+col, vals)
				addMark(col, vals)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func genericMaskedPlaceChecker(cand *models.Mock, recEntries []integrations.ClearIDEntry) func(field string) bool {
	if cand == nil || !mocknoise.HasMaskedValues(cand) {
		return nil
	}
	piiNames := genericPIIMaskedFieldNames(cand)
	if sm, okSM := genericMockStrictPIIBodyKeyMask(cand); okSM {
		var maskedByEntry map[string]bool
		if len(recEntries) == 0 {
			recEntries = extractGenericClearEntriesFromMock(cand)
		}
		for _, e := range recEntries {
			if e.Field == "" {
				continue
			}
			if genericValueMayMatchStrictPIIKind(e.Value, sm) ||
				genericFieldMatchesPIINames(e.Field, piiNames) ||
				genericValueMatchesDeclaredPIIKind(e.Value, piiNames) {
				if maskedByEntry == nil {
					maskedByEntry = make(map[string]bool, 2)
				}
				maskedByEntry[e.Field] = true
			}
		}
		return func(field string) bool {
			if field == "" {
				return false
			}
			if maskedByEntry != nil && maskedByEntry[field] {
				return true
			}
			return genericFieldMatchesPIINames(field, piiNames)
		}
	}
	rpm := mocknoise.NewRequestPlaceMatcher(cand)
	var maskedByEntry map[string]bool
	if len(recEntries) == 0 {
		recEntries = extractGenericClearEntriesFromMock(cand)
	}
	for _, e := range recEntries {
		if e.Field == "" {
			continue
		}
		if (rpm != nil && rpm.IsPlaceMasked(e.Field, e.Value)) ||
			genericFieldMatchesPIINames(e.Field, piiNames) ||
			genericValueMatchesDeclaredPIIKind(e.Value, piiNames) {
			if maskedByEntry == nil {
				maskedByEntry = make(map[string]bool, 2)
			}
			maskedByEntry[e.Field] = true
		}
	}
	return func(field string) bool {
		if field == "" {
			return false
		}
		if maskedByEntry != nil && maskedByEntry[field] {
			return true
		}
		if rpm != nil && rpm.IsPlaceMasked(field, "") {
			return true
		}
		return genericFieldMatchesPIINames(field, piiNames)
	}
}

func genericHasRecordedSetRanger(db integrations.MockMemDb) bool {
	if db == nil {
		return false
	}
	if _, ok := db.(integrations.RecordedSetRanger); ok {
		return true
	}
	if _, ok := db.(integrations.AllRecordedSetRanger); ok {
		return true
	}
	if base, unwrapped := unwrapGenericBaseDBWithFlag(db); unwrapped && base != nil {
		if _, ok := base.(integrations.RecordedSetRanger); ok {
			return true
		}
		if _, ok := base.(integrations.AllRecordedSetRanger); ok {
			return true
		}
	}
	return false
}

type genericLearnedMarkSetCacheSlot struct{}

type genericLearnedMarkSetCacheKey struct {
	structGen    uint64
	stageGen     uint64
	revKind      uint64
	setGen       uint64
	consumedLen  int
	consumedHash uint64
	extraLen     int
	extraHash    uint64
}

type genericLearnedMarkSetCache struct {
	mu       sync.Mutex
	key      genericLearnedMarkSetCacheKey
	entries  []*models.Mock
	valid    bool
	building map[genericLearnedMarkSetCacheKey]chan struct{}
}

func genericAllOpenTestMocksForLearnedMark(db integrations.MockMemDb, extra []*models.Mock) []*models.Mock {
	var consumed []*models.Mock
	if c, ok := integrations.ConsumedInCallView(db); ok && len(c) > 0 {
		consumed = c
	}
	var cache *genericLearnedMarkSetCache
	var cacheKey genericLearnedMarkSetCacheKey
	var buildCh chan struct{}
	if db != nil {
		keepDb := genericKeepDB(db)
		if keepDb != nil {
			structGen := genericStructuralStagingGen(db)
			setGen, hasSetGen := genericMaskedSetKey(keepDb)
			var stageGen, revKind uint64
			stageOK := true
			if sg, okSG := db.(integrations.StagingGenerations); okSG {
				stageGen = sg.StagingGeneration()
				if !integrations.KeptGeneration(stageGen) {
					stageOK = false
				}
			}
			if rr, okRR := db.(genericSpentBgRevReader); okRR {
				revKind = rr.RevisionByKind(models.GENERIC)
				if !integrations.KeptGeneration(revKind) {
					stageOK = false
				}
			}
			if stageOK && structGen != 0 && hasSetGen && setGen != 0 && integrations.KeptGeneration(setGen) {
				if v, kept := integrations.Keep(keepDb, genericLearnedMarkSetCacheSlot{}, func() any {
					return &genericLearnedMarkSetCache{}
				}); kept {
					cache, _ = v.(*genericLearnedMarkSetCache)
				}
				if cache != nil {
					cacheKey = genericLearnedMarkSetCacheKey{
						structGen:    structGen,
						stageGen:     stageGen,
						revKind:      revKind,
						setGen:       setGen,
						consumedLen:  len(consumed),
						consumedHash: hashGenericMockSlicePtrs(consumed),
						extraLen:     len(extra),
						extraHash:    hashGenericMockSlicePtrs(extra),
					}
					for {
						hit, waitCh, gotHit := func() ([]*models.Mock, chan struct{}, bool) {
							cache.mu.Lock()
							defer cache.mu.Unlock()
							if cache.valid && cache.key == cacheKey {
								return cache.entries, nil, true
							}
							if cache.building != nil {
								if ch, busy := cache.building[cacheKey]; busy {
									return nil, ch, false
								}
							} else {
								cache.building = make(map[genericLearnedMarkSetCacheKey]chan struct{}, 2)
							}
							buildCh = make(chan struct{})
							cache.building[cacheKey] = buildCh
							return nil, nil, false
						}()
						if gotHit {
							return hit
						}
						if waitCh != nil {
							<-waitCh
							continue
						}
						break
					}
					defer func() {
						if buildCh != nil {
							func() {
								cache.mu.Lock()
								defer cache.mu.Unlock()
								delete(cache.building, cacheKey)
							}()
							close(buildCh)
						}
					}()
				}
			}
		}
	}
	var out []*models.Mock
	seenPtr := make(map[*models.Mock]struct{}, len(extra)+8)
	seenName := make(map[string]struct{}, len(extra)+8)
	addSlice := func(ms []*models.Mock) {
		for _, m := range ms {
			if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
				continue
			}
			if _, dup := seenPtr[m]; dup {
				continue
			}
			if m.Name != "" {
				if _, dup := seenName[m.Name]; dup {
					continue
				}
				seenName[m.Name] = struct{}{}
			}
			seenPtr[m] = struct{}{}
			out = append(out, m)
		}
	}
	if ol, ok := db.(integrations.OwnedLister); ok && ol != nil {
		if _, owned, has := ol.OwnedRecordings(); has && len(owned) > 0 {
			addSlice(owned)
		}
	}
	if len(consumed) > 0 {
		addSlice(consumed)
	}
	if rp, ok := db.(integrations.RunPlacer); ok && rp != nil {
		addSlice(rp.OpenTestRecordings())
	}
	if db != nil {
		if !genericHasRecordedSetRanger(db) {
			_, _ = integrations.RangeAllRecordedSet(db, func(_ string, load func() (*models.Mock, error)) bool {
				if m, err := load(); err == nil && m != nil {
					addSlice([]*models.Mock{m})
				}
				return true
			})
		}
	}
	addSlice(extra)
	if cache != nil {
		func() {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			cache.key = cacheKey
			cache.entries = out
			cache.valid = true
		}()
	}
	return out
}

// isGenericBareReceiptWriteRequest reports whether the live request bytes
// represent a proven mutating write (never a read or session command).
func isGenericBareReceiptWriteRequest(
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
) bool {
	if len(reqBuff) > 0 {
		return isGenericOutsideWriteRequest(mockDb, reqBuff)
	}
	if len(liveRaw) > 0 {
		return isGenericOutsideWriteRequest(mockDb, [][]byte{liveRaw})
	}
	return false
}

// isGenericBareReceiptWriteCandidate reports whether the live request is a
// proven mutating write whose recorded answer carries no application data.
func isGenericBareReceiptWriteCandidate(
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	cand *models.Mock,
) bool {
	if cand == nil || !genericMockIsBareReceipt(cand) {
		return false
	}
	return isGenericBareReceiptWriteRequest(mockDb, reqBuff, liveRaw)
}

// genericLearnedMarkBatchChecker amortizes live-entry extraction, open-test
// set assembly, and LearnedMarkRule5Lookup construction across all candidates
// evaluated for one live request in findDynamicValMatchOutcomeInternalMode.
type genericLearnedMarkBatchChecker struct {
	liveReady       bool
	liveRaw         []byte
	liveEntries     []integrations.ClearIDEntry
	liveByField     map[string][]string
	liveFieldOrder  []string
	isWriteReqReady bool
	isWriteReq      bool
	extract         func(*models.Mock) []integrations.ClearIDEntry
	allSetReady     bool
	allSet          []*models.Mock
	fakes           *mocknoise.DeliveredFakes
	rule5ByKey      map[string]*integrations.LearnedMarkRule5Lookup
}

func (b *genericLearnedMarkBatchChecker) ensureLive(reqBuff [][]byte, liveRaw []byte) bool {
	if b.liveReady {
		return len(b.liveEntries) > 0
	}
	b.liveReady = true
	if len(liveRaw) == 0 {
		total := totalBytes(reqBuff)
		if total == 0 || total > maxGenericDynamicValBytes {
			return false
		}
		liveRaw = joinChunksBounded(reqBuff, total)
	}
	b.liveRaw = liveRaw
	b.liveEntries = extractGenericClearEntries(liveRaw)
	if len(b.liveEntries) == 0 {
		return false
	}
	b.liveByField, b.liveFieldOrder = groupGenericClearEntriesByFieldOrdered(b.liveEntries)
	return true
}

func (b *genericLearnedMarkBatchChecker) allows(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	cand *models.Mock,
	extraSetMocks []*models.Mock,
	baseOpts dynamicval.Options,
) bool {
	if cand == nil || (len(cand.Spec.ReqBodyNoise) == 0 && len(cand.Noise) == 0) {
		return true
	}
	marks := genericLearnedMarksOf(cand)
	if len(marks) > 0 {
		return genericLearnedMarkAllowsCandidate(ctx, mockDb, reqBuff, liveRaw, cand, extraSetMocks, baseOpts)
	}
	if !b.ensureLive(reqBuff, liveRaw) {
		return true
	}
	if b.extract == nil {
		b.extract = genericMemoizedClearEntriesExtractor(mockDb)
	}
	recEntries := b.extract(cand)
	if len(recEntries) == 0 {
		return true
	}
	sm, okSM := genericMockStrictPIIBodyKeyMask(cand)
	var isMaskedPlace func(string) bool
	maskKey := ""
	if okSM {
		piiNames := genericPIIMaskedFieldNames(cand)
		var maskedByEntry map[string]bool
		var sb strings.Builder
		sb.WriteString("sm:")
		sb.WriteByte(byte('0' + sm))
		for _, e := range recEntries {
			if e.Field == "" {
				continue
			}
			if genericValueMayMatchStrictPIIKind(e.Value, sm) ||
				genericFieldMatchesPIINames(e.Field, piiNames) ||
				genericValueMatchesDeclaredPIIKind(e.Value, piiNames) {
				if maskedByEntry == nil {
					maskedByEntry = make(map[string]bool, 2)
				}
				if !maskedByEntry[e.Field] {
					maskedByEntry[e.Field] = true
					sb.WriteByte('|')
					sb.WriteString(e.Field)
				}
			}
		}
		maskKey = sb.String()
		isMaskedPlace = func(field string) bool {
			if field == "" {
				return false
			}
			if maskedByEntry != nil && maskedByEntry[field] {
				return true
			}
			return genericFieldMatchesPIINames(field, piiNames)
		}
	} else {
		isMaskedPlace = genericMaskedPlaceChecker(cand, recEntries)
	}

	recByField := groupGenericClearEntriesByField(recEntries)
	type listFieldDiff struct {
		field   string
		remRec  []string
		remLive []string
	}
	var unmaskedDiffs []listFieldDiff
	for _, field := range b.liveFieldOrder {
		if isMaskedPlace != nil && isMaskedPlace(field) {
			continue
		}
		remRec, remLive := cancelGenericEqualFieldValues(recByField[field], b.liveByField[field])
		if len(remLive) == 0 {
			continue
		}
		unmaskedDiffs = append(unmaskedDiffs, listFieldDiff{field: field, remRec: remRec, remLive: remLive})
	}
	if len(unmaskedDiffs) == 0 {
		return true
	}
	if !b.allSetReady {
		b.allSetReady = true
		if !genericHasRecordedSetRanger(mockDb) || (!integrations.IsOutsideTest(mockDb) && !integrations.OutsideTestView(mockDb)) {
			b.allSet = genericAllOpenTestMocksForLearnedMark(mockDb, extraSetMocks)
		}
		b.fakes = integrations.DeliveredPIIMaskedFakes(mockDb)
	}
	if !b.isWriteReqReady {
		b.isWriteReqReady = true
		b.isWriteReq = isGenericBareReceiptWriteRequest(mockDb, reqBuff, b.liveRaw)
	}
	bareReceipt := b.isWriteReq && genericMockIsBareReceipt(cand)
	var rule5 *integrations.LearnedMarkRule5Lookup
	if maskKey != "" {
		r5Key := maskKey + "|br=0"
		if bareReceipt {
			r5Key = maskKey + "|br=1"
		}
		if b.rule5ByKey != nil {
			rule5 = b.rule5ByKey[r5Key]
		}
		if rule5 == nil {
			rule5 = integrations.NewLearnedMarkRule5Lookup(mockDb, models.GENERIC, b.allSet, b.extract, b.fakes, isMaskedPlace)
			rule5.SetLiveEntries(b.liveEntries)
			rule5.SetBareReceiptWrite(bareReceipt)
			if b.rule5ByKey == nil {
				b.rule5ByKey = make(map[string]*integrations.LearnedMarkRule5Lookup, 2)
			}
			b.rule5ByKey[r5Key] = rule5
		}
	} else {
		rule5 = integrations.NewLearnedMarkRule5Lookup(mockDb, models.GENERIC, b.allSet, b.extract, b.fakes, isMaskedPlace)
		rule5.SetLiveEntries(b.liveEntries)
		rule5.SetBareReceiptWrite(bareReceipt)
	}
	for _, d := range unmaskedDiffs {
		for _, lv := range d.remLive {
			if len(d.remRec) == 0 {
				if rule5.RefusesField(cand, d.field, "", lv) {
					return false
				}
				continue
			}
			allRefused := true
			for _, rv := range d.remRec {
				if !rule5.RefusesField(cand, d.field, rv, lv) {
					allRefused = false
					break
				}
			}
			if allRefused {
				return false
			}
		}
	}
	return true
}

// genericLearnedMarkAllowsCandidate enforces learned-mark precedence and Rule 5
// via integrations.FilterByLearnedMarkPrecedenceWithRule5 using the same
// extractGenericClearEntriesFromMock extractor as SelectOwnMaskedShapeFallbackWithLookup.
func genericLearnedMarkAllowsCandidate(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	cand *models.Mock,
	extraSetMocks []*models.Mock,
	baseOpts dynamicval.Options,
) bool {
	if cand == nil || (len(cand.Spec.ReqBodyNoise) == 0 && len(cand.Noise) == 0) {
		return true
	}
	marks := genericLearnedMarksOf(cand)
	if len(marks) == 0 {
		// Secret/PII-masked recording with no learned marks: never treat
		// m.Noise as learned marks for Rules 1-4, but still enforce shared
		// RefusesField on differing UNMASKED fields (e.g. customer).
		if len(liveRaw) == 0 {
			total := totalBytes(reqBuff)
			if total == 0 || total > maxGenericDynamicValBytes {
				return true
			}
			liveRaw = joinChunksBounded(reqBuff, total)
		}
		liveEntries := extractGenericClearEntries(liveRaw)
		if len(liveEntries) == 0 {
			return true
		}
		extract := genericMemoizedClearEntriesExtractor(mockDb)
		recEntries := extract(cand)
		if len(recEntries) == 0 {
			return true
		}
		isMaskedPlace := genericMaskedPlaceChecker(cand, recEntries)
		recByField := groupGenericClearEntriesByField(recEntries)
		liveByField, liveFieldOrder := groupGenericClearEntriesByFieldOrdered(liveEntries)
		type listFieldDiff struct {
			field   string
			remRec  []string
			remLive []string
		}
		var unmaskedDiffs []listFieldDiff
		for _, field := range liveFieldOrder {
			if isMaskedPlace != nil && isMaskedPlace(field) {
				continue
			}
			remRec, remLive := cancelGenericEqualFieldValues(recByField[field], liveByField[field])
			if len(remLive) == 0 {
				continue
			}
			unmaskedDiffs = append(unmaskedDiffs, listFieldDiff{field: field, remRec: remRec, remLive: remLive})
		}
		if len(unmaskedDiffs) == 0 {
			return true
		}
		var allSet []*models.Mock
		if !genericHasRecordedSetRanger(mockDb) || (!integrations.IsOutsideTest(mockDb) && !integrations.OutsideTestView(mockDb)) {
			allSet = genericAllOpenTestMocksForLearnedMark(mockDb, extraSetMocks)
		}
		fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
		rule5 := integrations.NewLearnedMarkRule5Lookup(mockDb, models.GENERIC, allSet, extract, fakes, isMaskedPlace)
		rule5.SetLiveEntries(liveEntries)
		rule5.SetBareReceiptWrite(isGenericBareReceiptWriteCandidate(mockDb, reqBuff, liveRaw, cand))
		for _, d := range unmaskedDiffs {
			for _, lv := range d.remLive {
				if len(d.remRec) == 0 {
					if rule5.RefusesField(cand, d.field, "", lv) {
						return false
					}
					continue
				}
				allRefused := true
				for _, rv := range d.remRec {
					if !rule5.RefusesField(cand, d.field, rv, lv) {
						allRefused = false
						break
					}
				}
				if allRefused {
					return false
				}
			}
		}
		return true
	}
	if len(liveRaw) == 0 {
		total := totalBytes(reqBuff)
		if total == 0 || total > maxGenericDynamicValBytes {
			return true
		}
		liveRaw = joinChunksBounded(reqBuff, total)
	}
	liveEntries := extractGenericClearEntries(liveRaw)
	if len(liveEntries) == 0 {
		return true
	}
	allSet := genericAllOpenTestMocksForLearnedMark(mockDb, extraSetMocks)
	recEntries := extractGenericClearEntriesFromMock(cand)
	isMaskedPlace := genericMaskedPlaceChecker(cand, recEntries)
	isWriteReq := isGenericBareReceiptWriteRequest(mockDb, reqBuff, liveRaw)
	winners := integrations.FilterByLearnedMarkPrecedenceWithRule5BareReceipt(
		mockDb,
		liveEntries,
		[]*models.Mock{cand},
		allSet,
		integrations.DeliveredPIIMaskedFakes(mockDb),
		extractGenericClearEntriesFromMock,
		genericLearnedMarksOf,
		isMaskedPlace,
		func() bool {
			return genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRaw, baseOpts)
		},
		func(m *models.Mock) bool {
			return isWriteReq && genericMockIsBareReceipt(m)
		},
	)
	if len(winners) > 0 {
		return true
	}
	// For opaque non-TDS binary exchanges or unmarked sibling dynamic/unclear
	// fields, still enforce Rules 1-2 (no unmarked match in set or elsewhere)
	// and ask the shared RefusesField helper on every differing field (using
	// 1-for-1 equal-item removal for multi-item list fields).
	recByField := groupGenericClearEntriesByField(recEntries)
	liveByField, liveFieldOrder := groupGenericClearEntriesByFieldOrdered(liveEntries)
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	extract := genericMemoizedClearEntriesExtractor(mockDb)
	rule5 := integrations.NewLearnedMarkRule5Lookup(mockDb, models.GENERIC, allSet, extract, fakes, isMaskedPlace)
	rule5.SetLiveEntries(liveEntries)
	rule5.SetBareReceiptWrite(isWriteReq && genericMockIsBareReceipt(cand))
	if !genericHasOpaqueNonTDSBinaryPiece(cand) {
		candOpts := baseOpts
		if candOpts.RecordedAt.IsZero() {
			candOpts.RecordedAt = cand.Spec.ReqTimestampMock
		}
		allUnmarkedDiffsAllowed := true
		sawUnmarkedDiff := false
		for _, field := range liveFieldOrder {
			if _, isMarked := marks[field]; isMarked || (isMaskedPlace != nil && isMaskedPlace(field)) {
				continue
			}
			remRec, remLive := cancelGenericEqualFieldValues(recByField[field], liveByField[field])
			if len(remLive) == 0 {
				continue
			}
			sawUnmarkedDiff = true
			for _, lv := range remLive {
				if len(remRec) == 0 {
					allUnmarkedDiffsAllowed = false
					break
				}
				allDiff := true
				allRule5Refused := true
				for _, rv := range remRec {
					v, _, _ := dynamicval.MatchFieldValueVerdict(field, rv, lv, candOpts)
					if v != dynamicval.VerdictDifferent || isGenericLearnedMarkPlainNumOrFlag(rv, lv) {
						allDiff = false
					}
					if !rule5.RefusesField(cand, field, rv, lv) {
						allRule5Refused = false
					}
				}
				if allDiff || allRule5Refused {
					allUnmarkedDiffsAllowed = false
					break
				}
			}
			if !allUnmarkedDiffsAllowed {
				break
			}
		}
		if !sawUnmarkedDiff || !allUnmarkedDiffsAllowed {
			return false
		}
	}
	for _, other := range allSet {
		if other == nil || other == cand {
			continue
		}
		if len(genericLearnedMarksOf(other)) > 0 {
			continue
		}
		otherEntries := extract(other)
		if integrations.ClassifyLearnedMarkMatch(liveEntries, otherEntries, nil, fakes, isMaskedPlace) == integrations.LearnedMarkUnmarkedMatch {
			return false
		}
	}
	if genericMarkedRowBlockedByRecordedElsewhere(ctx, mockDb, cand, reqBuff, liveRaw, baseOpts) {
		return false
	}
	for _, field := range liveFieldOrder {
		if _, isMarked := marks[field]; !isMarked {
			continue
		}
		remRec, remLive := cancelGenericEqualFieldValues(recByField[field], liveByField[field])
		for _, lv := range remLive {
			if len(remRec) == 0 {
				if rule5.RefusesField(cand, field, "", lv) {
					return false
				}
				continue
			}
			allRefused := true
			for _, rv := range remRec {
				if !rule5.RefusesField(cand, field, rv, lv) {
					allRefused = false
					break
				}
			}
			if allRefused {
				return false
			}
		}
	}
	return true
}

// genericOpenOwnRule5Refuses checks an open-test own unused candidate against
// the shared LearnedMarkRule5Lookup.RefusesField helper (Step 1 origin and
// Step 2 open-test repeat/earlier-presence rule) across all differing clear
// entries and dynamic-match unclear diffs.
func genericOpenOwnRule5Refuses(
	mockDb integrations.MockMemDb,
	cand *models.Mock,
	liveRaw []byte,
	unclearDiffs []genericOpenOwnDiff,
	extraSetMocks []*models.Mock,
	cached **integrations.LearnedMarkRule5Lookup,
) bool {
	if mockDb == nil || cand == nil || integrations.IsOutsideTest(mockDb) || integrations.OutsideTestView(mockDb) {
		return false
	}
	recEntries := extractGenericClearEntriesFromMock(cand)
	isMasked := genericMaskedPlaceChecker(cand, recEntries)
	// Check lazily whether ANY unmasked field actually differs before building
	// LearnedMarkRule5Lookup (avoids an unnecessary whole-set scan when only a
	// masked field such as an email/secret differs).
	type fieldDiff struct {
		field, recVal, liveVal string
	}
	var diffs []fieldDiff
	var liveEntries []integrations.ClearIDEntry
	if len(liveRaw) > 0 && len(recEntries) > 0 {
		liveEntries = extractGenericClearEntries(liveRaw)
		if len(liveEntries) > 0 {
			recByField := groupGenericClearEntriesByField(recEntries)
			liveByField, liveFieldOrder := groupGenericClearEntriesByFieldOrdered(liveEntries)
			for _, field := range liveFieldOrder {
				if isMasked != nil && isMasked(field) {
					continue
				}
				remRec, remLive := cancelGenericEqualFieldValues(recByField[field], liveByField[field])
				if len(remRec) == 0 || len(remLive) == 0 {
					continue
				}
				for i, lv := range remLive {
					rv := remRec[0]
					if i < len(remRec) {
						rv = remRec[i]
					}
					if isDateOrTimeShapePair(rv, lv) || (isDateOrTimeLeaf(rv) && isDateOrTimeLeaf(lv)) {
						continue
					}
					diffs = append(diffs, fieldDiff{field: field, recVal: rv, liveVal: lv})
				}
			}
		}
	}
	for _, d := range unclearDiffs {
		if d.recVal == d.liveVal {
			continue
		}
		if isDateOrTimeShapePair(d.recVal, d.liveVal) || (isDateOrTimeLeaf(d.recVal) && isDateOrTimeLeaf(d.liveVal)) {
			continue
		}
		field := d.field
		if field == "" {
			field = "payload"
		}
		if isMasked != nil && isMasked(field) {
			continue
		}
		diffs = append(diffs, fieldDiff{field: field, recVal: d.recVal, liveVal: d.liveVal})
	}
	if len(diffs) == 0 {
		return false
	}
	// If every remaining unmasked diff is a bare structured ID (UUID/ULID/hex)
	// or a 1..4-digit number that did NOT come into this test via Step 1 origin,
	// RefusesField is guaranteed to return false without building the whole-set
	// summary.
	var step1Opts dynamicval.Options
	step1Loaded := false
	needsLookup := false
	isSmallNum := func(s string) bool {
		return len(s) >= 1 && len(s) <= 4 && isAllASCIIDigits(s)
	}
	for _, d := range diffs {
		bareID := dynamicval.IsBareStructuredID(d.recVal) && dynamicval.IsBareStructuredID(d.liveVal)
		smallNum := isSmallNum(d.liveVal) && (d.recVal == "" || isSmallNum(d.recVal))
		if !bareID && !smallNum {
			needsLookup = true
			break
		}
		if !step1Loaded {
			step1Loaded = true
			step1Opts = integrations.DynamicValOptions(mockDb, time.Time{})
		}
		if smallNum {
			if step1Opts.IsInboundFieldValue != nil && step1Opts.IsInboundFieldValue(d.field, d.recVal) {
				needsLookup = true
				break
			}
			continue
		}
		if (step1Opts.IsKnownValue != nil && step1Opts.IsKnownValue(d.recVal)) ||
			(step1Opts.IsInboundFieldValue != nil && step1Opts.IsInboundFieldValue(d.field, d.recVal)) {
			needsLookup = true
			break
		}
	}
	if !needsLookup {
		return false
	}
	var rule5 *integrations.LearnedMarkRule5Lookup
	if isMasked == nil && cached != nil && *cached != nil {
		rule5 = *cached
	} else {
		allSet := genericAllOpenTestMocksForLearnedMark(mockDb, extraSetMocks)
		fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
		extract := genericMemoizedClearEntriesExtractor(mockDb)
		rule5 = integrations.NewLearnedMarkRule5Lookup(mockDb, models.GENERIC, allSet, extract, fakes, isMasked)
		if isMasked == nil && cached != nil {
			*cached = rule5
		}
	}
	if len(liveEntries) > 0 {
		rule5.SetLiveEntries(liveEntries)
	}
	rule5.SetBareReceiptWrite(isGenericBareReceiptWriteCandidate(mockDb, nil, liveRaw, cand))
	for _, d := range diffs {
		if rule5.RefusesField(cand, d.field, d.recVal, d.liveVal) {
			return true
		}
	}
	return false
}

// isGenericPauseOrderNumberDiff reports whether every differing non-date field
// between cand and liveRaw is an app-made dated order number (e.g.
// ORD-20261229-1001 -> ORD-20261230-4821) so pause bare-receipt admission
// never weakens non-order-number bare-receipt guards.
func isGenericPauseOrderNumberDiff(cand *models.Mock, liveRaw []byte) bool {
	if cand == nil || len(liveRaw) == 0 {
		return false
	}
	recEntries := extractGenericClearEntriesFromMock(cand)
	liveEntries := extractGenericClearEntries(liveRaw)
	if len(recEntries) == 0 || len(liveEntries) == 0 {
		return false
	}
	recByField := groupGenericClearEntriesByField(recEntries)
	liveByField, liveFieldOrder := groupGenericClearEntriesByFieldOrdered(liveEntries)
	sawOrder := false
	for _, field := range liveFieldOrder {
		remRec, remLive := cancelGenericEqualFieldValues(recByField[field], liveByField[field])
		if len(remRec) == 0 || len(remLive) == 0 {
			continue
		}
		for i, lv := range remLive {
			rv := remRec[0]
			if i < len(remRec) {
				rv = remRec[i]
			}
			if isGenericDatedOrderPair(rv, lv) {
				sawOrder = true
				continue
			}
			if isDateOrTimeLeaf(rv) && isDateOrTimeLeaf(lv) {
				continue
			}
			return false
		}
	}
	return sawOrder
}

// genericPauseBareReceiptRule5Refuses asks the shared Commit 5 RefusesField
// helper (pause cross-bucket Step 1 + Step 2) whether a differing unclear
// value on a non-lock bare-receipt write in a pause must be refused.
func genericPauseBareReceiptRule5Refuses(
	mockDb integrations.MockMemDb,
	cand *models.Mock,
	liveRaw []byte,
	pool []*models.Mock,
	cached **integrations.LearnedMarkRule5Lookup,
) bool {
	if mockDb == nil || cand == nil {
		return false
	}
	if recRaw, ok := mockRecordedRawBounded(cand); ok && len(recRaw) > 0 {
		payload := string(recRaw)
		target := extractGenericWriteTableContext(recRaw)
		if target == "" {
			target = payload
		}
		if integrations.ClassifyLockShape(target, payload) {
			return true
		}
	}
	recEntries := extractGenericClearEntriesFromMock(cand)
	if len(recEntries) == 0 || len(liveRaw) == 0 {
		return true
	}
	liveEntries := extractGenericClearEntries(liveRaw)
	if len(liveEntries) == 0 {
		return true
	}
	isMasked := genericMaskedPlaceChecker(cand, recEntries)
	var rule5 *integrations.LearnedMarkRule5Lookup
	if isMasked == nil && cached != nil && *cached != nil {
		rule5 = *cached
	} else {
		allSet := genericAllOpenTestMocksForLearnedMark(mockDb, pool)
		fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
		extract := genericMemoizedClearEntriesExtractor(mockDb)
		rule5 = integrations.NewLearnedMarkRule5Lookup(mockDb, models.GENERIC, allSet, extract, fakes, isMasked)
		if isMasked == nil && cached != nil {
			*cached = rule5
		}
	}
	rule5.SetLiveEntries(liveEntries)
	rule5.SetBareReceiptWrite(isGenericBareReceiptWriteCandidate(mockDb, nil, liveRaw, cand))
	recByField := groupGenericClearEntriesByField(recEntries)
	liveByField, liveFieldOrder := groupGenericClearEntriesByFieldOrdered(liveEntries)
	checkedDiff := false
	for _, field := range liveFieldOrder {
		remRec, remLive := cancelGenericEqualFieldValues(recByField[field], liveByField[field])
		if len(remRec) == 0 || len(remLive) == 0 {
			continue
		}
		for _, lv := range remLive {
			checkedDiff = true
			allRefused := true
			for _, rv := range remRec {
				if !rule5.RefusesField(cand, field, rv, lv) {
					allRefused = false
					break
				}
			}
			if allRefused {
				return true
			}
		}
	}
	return !checkedDiff
}

// applyGenericPauseOrderNumberAdmit clears bareReceiptWriteRefused (or re-runs
// unclear matching when fromUnclearWrite stopped early) on a pause bare-receipt
// write whose only non-date difference is a dated order number (e.g.
// ORD-20261230-1569 -> ORD-20261230-6007), provided Commit 5 Rule 5 (Step 1 +
// Step 2) does not refuse it and it is not a lock-name write.
func applyGenericPauseOrderNumberAdmit(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	cand *models.Mock,
	recPrep, livePrep *preparedGenericPayload,
	liveRaw []byte,
	pool []*models.Mock,
	opts dynamicval.Options,
	echo *genericDynamicEchoState,
	scopeKey genericDynamicScopeKey,
	hasScope bool,
	candNoise *util.NoiseChecker,
	tdsHookRecLookup func(string) bool,
	work *int,
	inOpenTest, atAppStart, liveHasDate, isBareReceipt bool,
	pauseRule5 **integrations.LearnedMarkRule5Lookup,
	res *dynamicMatchResult,
) {
	if res == nil || inOpenTest || atAppStart || opts.IndexIncomplete || !isBareReceipt {
		return
	}
	if liveHasDate && res.sameDistDateCount == 0 {
		return
	}
	if !isGenericPauseOrderNumberDiff(cand, liveRaw) {
		return
	}
	if !res.matched && res.verdict.fromUnclearWrite &&
		!genericPauseBareReceiptRule5Refuses(mockDb, cand, liveRaw, pool, pauseRule5) {
		*res = matchGenericDynamicPreparedWithLookupsModePIIHookOpenOwn(
			ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true,
			candNoise, nil, nil, false, "", tdsHookRecLookup, work, true, true, nil,
		)
		res.bareReceiptWriteRefused = false
		return
	}
	if res.matched && res.bareReceiptWriteRefused &&
		!isGenericLockNameWriteRefusal(cand, *res) &&
		!genericPauseBareReceiptRule5Refuses(mockDb, cand, liveRaw, pool, pauseRule5) {
		res.bareReceiptWriteRefused = false
	}
}

func genericHasOpaqueNonTDSBinaryPiece(m *models.Mock) bool {
	if m == nil {
		return false
	}
	hasBin := false
	for _, req := range m.Spec.GenericRequests {
		for _, msg := range req.Message {
			if strings.EqualFold(msg.Type, "binary") || strings.EqualFold(msg.Type, "base64") {
				hasBin = true
			}
		}
	}
	if !hasBin {
		return false
	}
	raw, ok := recordedPayloadsBytes(m.Spec.GenericRequests, maxGenericDynamicValBytes)
	if !ok || len(raw) == 0 {
		return true
	}
	_, _, isTDS := reassembleTDSPacket(raw)
	return !isTDS
}

const maxGenericClearEntriesCache = 32768

func genericMemoizedClearEntriesExtractor(mockDb integrations.MockMemDb) func(*models.Mock) []integrations.ClearIDEntry {
	echo, _, _, _ := getGenericDynamicEcho(mockDb)
	if echo != nil {
		return func(m *models.Mock) []integrations.ClearIDEntry {
			if m == nil {
				return nil
			}
			echo.clearEntriesMu.Lock()
			if entries, ok := echo.clearEntriesCache[m]; ok {
				echo.clearEntriesMu.Unlock()
				return entries
			}
			echo.clearEntriesMu.Unlock()
			entries := extractGenericClearEntriesFromMock(m)
			echo.clearEntriesMu.Lock()
			if echo.clearEntriesCache == nil {
				echo.clearEntriesCache = make(map[*models.Mock][]integrations.ClearIDEntry, 64)
			}
			if len(echo.clearEntriesCache) < maxGenericClearEntriesCache {
				echo.clearEntriesCache[m] = entries
			}
			echo.clearEntriesMu.Unlock()
			return entries
		}
	}
	var mu sync.Mutex
	local := make(map[*models.Mock][]integrations.ClearIDEntry, 64)
	return func(m *models.Mock) []integrations.ClearIDEntry {
		if m == nil {
			return nil
		}
		mu.Lock()
		if entries, ok := local[m]; ok {
			mu.Unlock()
			return entries
		}
		mu.Unlock()
		entries := extractGenericClearEntriesFromMock(m)
		mu.Lock()
		if len(local) < maxGenericClearEntriesCache {
			local[m] = entries
		}
		mu.Unlock()
		return entries
	}
}

func groupGenericClearEntriesByField(entries []integrations.ClearIDEntry) map[string][]string {
	out := make(map[string][]string, len(entries))
	for _, e := range entries {
		if e.Field == "" {
			continue
		}
		out[e.Field] = append(out[e.Field], e.Value)
	}
	return out
}

func groupGenericClearEntriesByFieldOrdered(entries []integrations.ClearIDEntry) (map[string][]string, []string) {
	out := make(map[string][]string, len(entries))
	order := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Field == "" {
			continue
		}
		if _, seen := out[e.Field]; !seen {
			order = append(order, e.Field)
		}
		out[e.Field] = append(out[e.Field], e.Value)
	}
	return out, order
}

// cancelGenericEqualFieldValues removes 1-for-1 equal items present on both
// sides of a field (critical for multi-item JSON lists that share one field
// name such as "body.tags[]"), returning only the unmatched recorded and live
// items in original order.
func cancelGenericEqualFieldValues(recVals, liveVals []string) (remRec, remLive []string) {
	if len(recVals) == 0 || len(liveVals) == 0 {
		return recVals, liveVals
	}
	if len(recVals) == 1 && len(liveVals) == 1 {
		if recVals[0] == liveVals[0] {
			return nil, nil
		}
		return recVals, liveVals
	}
	usedRec := make([]bool, len(recVals))
	for _, lv := range liveVals {
		matched := false
		for i, rv := range recVals {
			if !usedRec[i] && rv == lv {
				usedRec[i] = true
				matched = true
				break
			}
		}
		if !matched {
			remLive = append(remLive, lv)
		}
	}
	for i, rv := range recVals {
		if !usedRec[i] {
			remRec = append(remRec, rv)
		}
	}
	return remRec, remLive
}

func isGenericLearnedMarkPlainNumOrFlag(recVal, liveVal string) bool {
	if isPlainNumericWord(recVal) || isPlainNumericWord(liveVal) {
		return true
	}
	isFlag := func(s string) bool {
		return strings.EqualFold(s, "true") || strings.EqualFold(s, "false")
	}
	return isFlag(recVal) && isFlag(liveVal)
}
