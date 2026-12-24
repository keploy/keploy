package replayer

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

const (
	mysqlCohortStubMaxReqBytes = 4096
	mysqlCohortIdxMaxBytes     = 4 << 20
	mysqlCohortIdxMaxEntries   = 65536
)

// mysqlCohortStubHeader is an unexported pointer-identity marker attached to
// cached cohort stubs' Spec.MySQLResponses[0].PacketBundle.Header so
// matchCommand observes len(MySQLResponses) > 0 and answeredStatus(stub)
// returns the recording's exact MySQL server status flags (for txAgrees and
// txSpanOf) without retaining response payloads in RAM.
var mysqlCohortStubHeader = &mysql.PacketInfo{Type: "__keploy_mysql_cohort_stub__"}

func isMySQLCohortStub(m *models.Mock) bool {
	return m != nil && len(m.Spec.MySQLResponses) == 1 && m.Spec.MySQLResponses[0].PacketBundle.Header == mysqlCohortStubHeader
}

type mysqlCohortEntry struct {
	globalIdx    int
	preSetSort   int64
	origLifetime models.Lifetime
	reqTsNano    int64
	exactKey     string
	stub         *models.Mock // immutable lightweight stub; nil when request exceeds mysqlCohortStubMaxReqBytes
}

type mysqlCohortIndex struct {
	entries            []mysqlCohortEntry // ascending GlobalIdx order
	byExact            map[string][]int   // exactKey -> entry indices in ascending GlobalIdx order
	hasPreSetSort      bool
	hasExtraAttrParams bool
	hasNoiseRules      bool
	reqTsMonotonic     bool
	estBytes           int64
}

// mysqlExecParamFingerprint computes a canonical parameter fingerprint that is
// a sound superset of paramValueEqual (equal values always produce the same
// key; unsupported value types return ("", false) so the caller falls back to
// scanning the in-memory cohort entries).
func mysqlExecParamFingerprint(params []mysql.Parameter) (string, bool) {
	if len(params) == 0 {
		return "0", true
	}
	var b strings.Builder
	b.Grow(len(params) * 16)
	b.WriteString(strconv.Itoa(len(params)))
	for _, p := range params {
		b.WriteByte('|')
		switch v := p.Value.(type) {
		case nil:
			b.WriteByte('N')
		case string:
			b.WriteByte('S')
			b.WriteString(strconv.Itoa(len(v)))
			b.WriteByte(':')
			b.WriteString(v)
		case []byte:
			b.WriteByte('B')
			b.WriteString(strconv.Itoa(len(v)))
			b.WriteByte(':')
			if len(v) <= 64 {
				b.WriteString(hex.EncodeToString(v))
			} else {
				sum := sha256.Sum256(v)
				b.WriteString(hex.EncodeToString(sum[:16]))
			}
		case int:
			b.WriteByte('I')
			b.WriteString(strconv.FormatInt(int64(v), 10))
		case int8:
			b.WriteByte('I')
			b.WriteString(strconv.FormatInt(int64(v), 10))
		case int16:
			b.WriteByte('I')
			b.WriteString(strconv.FormatInt(int64(v), 10))
		case int32:
			b.WriteByte('I')
			b.WriteString(strconv.FormatInt(int64(v), 10))
		case int64:
			b.WriteByte('I')
			b.WriteString(strconv.FormatInt(v, 10))
		case uint:
			b.WriteByte('U')
			b.WriteString(strconv.FormatUint(uint64(v), 10))
		case uint8:
			b.WriteByte('U')
			b.WriteString(strconv.FormatUint(uint64(v), 10))
		case uint16:
			b.WriteByte('U')
			b.WriteString(strconv.FormatUint(uint64(v), 10))
		case uint32:
			b.WriteByte('U')
			b.WriteString(strconv.FormatUint(uint64(v), 10))
		case uint64:
			b.WriteByte('U')
			b.WriteString(strconv.FormatUint(v, 10))
		case float32:
			f := float64(v)
			if !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f && f >= math.MinInt64 && f <= math.MaxInt64 {
				b.WriteByte('I')
				b.WriteString(strconv.FormatInt(int64(f), 10))
			} else {
				b.WriteByte('F')
				b.WriteString(strconv.FormatFloat(f, 'g', -1, 32))
			}
		case float64:
			if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v && v >= math.MinInt64 && v <= math.MaxInt64 {
				b.WriteByte('I')
				b.WriteString(strconv.FormatInt(int64(v), 10))
			} else {
				b.WriteByte('F')
				b.WriteString(strconv.FormatFloat(v, 'g', -1, 64))
			}
		default:
			return "", false
		}
	}
	s := b.String()
	if len(s) > 128 {
		sum := sha256.Sum256([]byte(s))
		return "H:" + hex.EncodeToString(sum[:16]), true
	}
	return s, true
}

func mysqlMockExactKey(m *models.Mock) (exactKey string, extraAttr bool) {
	if m == nil || len(m.Spec.MySQLRequests) != 1 {
		return "", false
	}
	r := &m.Spec.MySQLRequests[0]
	if r.Header == nil {
		return "", false
	}
	switch r.Header.Type {
	case comQuery:
		qp, ok := r.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || legacyRecordedQuery(qp) {
			return "", false
		}
		if readsQueryAttributes(qp.Query) {
			return "", true
		}
		id := sqlStatementIdentity(qp.Query)
		if id == "" {
			return "", false
		}
		return "Q\x00" + id, false

	case comStmtExecute:
		ep, ok := r.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || legacyRecorded(ep) {
			return "", false
		}
		q := r.StoredQuery()
		if q == "" {
			return "", false
		}
		if readsQueryAttributes(q) || len(ep.Parameters) != int(ep.ParameterCount) {
			return "", true
		}
		id := foldKey(sqlStatementIdentity(q))
		if id == "" {
			return "", false
		}
		fp, ok := mysqlExecParamFingerprint(ep.Parameters)
		if !ok {
			return "", false
		}
		return "EP\x00" + id + "\x00" + fp, false
	}
	return "", false
}

func mysqlLiveExactKey(req mysql.Request, decodeCtx *wire.DecodeContext, liveStatementParams int) string {
	if req.Header == nil {
		return ""
	}
	switch req.Header.Type {
	case comQuery:
		qp, ok := req.Message.(*mysql.QueryPacket)
		if !ok || qp == nil || readsLegacy(qp) || readsQueryAttributes(qp.Query) {
			return ""
		}
		id := sqlStatementIdentity(qp.Query)
		if id == "" {
			return ""
		}
		return "Q\x00" + id

	case comStmtExecute:
		ep, ok := req.Message.(*mysql.StmtExecutePacket)
		if !ok || ep == nil || decodeCtx == nil || decodeCtx.StmtIDToQuery == nil {
			return ""
		}
		q := strings.TrimSpace(decodeCtx.StmtIDToQuery[ep.StatementID])
		if q == "" || readsQueryAttributes(q) {
			return ""
		}
		id := foldKey(sqlStatementIdentity(q))
		if id == "" {
			return ""
		}
		params := executeOwnParameters(ep, liveStatementParams)
		fp, ok := mysqlExecParamFingerprint(params)
		if !ok {
			return ""
		}
		return "EP\x00" + id + "\x00" + fp
	}
	return ""
}

func estimateMySQLRequestBytes(reqs []mysql.Request) int {
	n := 0
	for i := range reqs {
		n += 96 + len(reqs[i].StoredQuery())
		if reqs[i].Header != nil && reqs[i].Header.Header != nil {
			n += int(reqs[i].Header.Header.PayloadLength)
		}
		switch msg := reqs[i].Message.(type) {
		case *mysql.QueryPacket:
			n += len(msg.Query) + len(msg.Parameters)*32
		case *mysql.StmtExecutePacket:
			for _, p := range msg.Parameters {
				n += 32 + len(p.Name)
				switch v := p.Value.(type) {
				case string:
					n += len(v)
				case []byte:
					n += len(v)
				}
			}
		}
	}
	return n
}

func buildMySQLCohortStub(om *models.Mock) (*models.Mock, int) {
	reqBytes := estimateMySQLRequestBytes(om.Spec.MySQLRequests)
	if reqBytes > mysqlCohortStubMaxReqBytes {
		return nil, 0
	}
	var meta map[string]string
	metaBytes := 0
	if len(om.Spec.Metadata) > 0 {
		for k, v := range om.Spec.Metadata {
			if k != "connID" && k != "type" && len(k)+len(v) > 256 {
				continue
			}
			if meta == nil {
				meta = make(map[string]string, len(om.Spec.Metadata))
			}
			meta[k] = v
			metaBytes += len(k) + len(v) + 16
		}
	}
	var resps []mysql.Response
	if len(om.Spec.MySQLResponses) > 0 {
		resp := mysql.Response{PacketBundle: mysql.PacketBundle{Header: mysqlCohortStubHeader}}
		if st, ok := answeredStatus(om); ok {
			resp.PacketBundle.Message = &mysql.OKPacket{StatusFlags: st}
		}
		resps = []mysql.Response{resp}
	}
	stub := &models.Mock{
		Version: om.Version,
		Name:    om.Name,
		Kind:    om.Kind,
		Noise:   om.Noise,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: om.Spec.ReqTimestampMock,
			ResTimestampMock: om.Spec.ResTimestampMock,
			ReqBodyNoise:     om.Spec.ReqBodyNoise,
			MySQLRequests:    om.Spec.MySQLRequests,
			MySQLResponses:   resps,
		},
		TestModeInfo: om.TestModeInfo,
	}
	return stub, 256 + len(om.Name) + reqBytes + metaBytes
}

func mysqlCohortCacheKey(keys []string) string {
	return "mysql\x00" + strings.Join(keys, "\x1f")
}

// getOrBuildMySQLCohortIndex returns the decode-once cohort index for keys on
// mockDb's active UnfilteredWindow, building and caching it on first touch.
// Returns (nil, nil) if the cohort exceeds the bounded memory cap or window
// caching is unavailable, letting the caller fall back cleanly to chunked
// disk streaming.
func getOrBuildMySQLCohortIndex(mockDb integrations.MockMemDb, keys []string) (*mysqlCohortIndex, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	cacheKey := mysqlCohortCacheKey(keys)
	if cached, ok := integrations.WindowCohortIndexGet(mockDb, cacheKey); ok {
		if idx, valid := cached.(*mysqlCohortIndex); valid {
			return idx, nil
		}
	}
	idx := &mysqlCohortIndex{
		byExact:        make(map[string][]int),
		reqTsMonotonic: true,
	}
	var (
		prevTs   int64
		hasPrev  bool
		aborted  bool
		totalEst int64 = 256
	)
	err := integrations.StreamWindowDiskCohortRaw(mockDb, models.MySQL, keys, 256, func(globalIdx int, om *models.Mock) bool {
		if om == nil || om.Kind != models.MySQL {
			return true
		}
		if len(idx.entries) >= mysqlCohortIdxMaxEntries {
			aborted = true
			return false
		}
		stub, stubBytes := buildMySQLCohortStub(om)
		ek, extraAttr := mysqlMockExactKey(om)
		if extraAttr {
			idx.hasExtraAttrParams = true
		}
		if len(om.Noise) > 0 || len(om.Spec.ReqBodyNoise) > 0 {
			idx.hasNoiseRules = true
		}
		preSet := om.TestModeInfo.SortOrder
		if preSet != 0 {
			idx.hasPreSetSort = true
		}
		tsNano := om.Spec.ReqTimestampMock.UnixNano()
		if hasPrev && tsNano < prevTs {
			idx.reqTsMonotonic = false
		}
		prevTs = tsNano
		hasPrev = true

		entryIdx := len(idx.entries)
		idx.entries = append(idx.entries, mysqlCohortEntry{
			globalIdx:    globalIdx,
			preSetSort:   preSet,
			origLifetime: om.TestModeInfo.Lifetime,
			reqTsNano:    tsNano,
			exactKey:     ek,
			stub:         stub,
		})
		if ek != "" {
			idx.byExact[ek] = append(idx.byExact[ek], entryIdx)
			totalEst += int64(len(ek)) + 16
		}
		totalEst += int64(96 + stubBytes)
		if totalEst > mysqlCohortIdxMaxBytes {
			aborted = true
			return false
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if aborted || len(idx.entries) == 0 {
		return nil, nil
	}
	idx.estBytes = totalEst
	integrations.WindowCohortIndexPut(mockDb, cacheKey, idx, totalEst)
	return idx, nil
}

// yieldMySQLCohortEntries materializes stamped off-heap candidates from
// entryIdxs (nil means all entries in [lo, hi)) in canonical (SortOrder, ID)
// order without mutating cached stubs. Returns any disk read error (for
// oversized stub==nil entries) via errOut.
func yieldMySQLCohortEntries(
	mockDb integrations.MockMemDb,
	idx *mysqlCohortIndex,
	stamp integrations.WindowCohortStampFunc,
	applyMapping bool,
	entryIdxs []int,
	lo, hi int,
	filterWindow func(*models.Mock) bool,
	visit func(*models.Mock) bool,
) error {
	count := hi - lo
	if entryIdxs != nil {
		count = len(entryIdxs)
	}
	if count <= 0 {
		return nil
	}
	entryAt := func(k int) *mysqlCohortEntry {
		if entryIdxs != nil {
			return &idx.entries[entryIdxs[k]]
		}
		return &idx.entries[lo+k]
	}

	if idx.hasPreSetSort {
		var all []*models.Mock
		for k := 0; k < count; k++ {
			e := entryAt(k)
			var mk *models.Mock
			if e.stub == nil {
				decoded, derr := integrations.WindowDecodeOffHeapAt(mockDb, e.globalIdx)
				if derr != nil {
					return derr
				}
				if decoded == nil {
					continue
				}
				mk = decoded
			} else {
				cand := *e.stub
				postServe, inc := stamp(&cand, e.globalIdx, e.preSetSort, e.origLifetime)
				if !inc {
					continue
				}
				if postServe != nil {
					mk = postServe
				} else {
					mk = &cand
				}
				if !integrations.WindowFilterMock(mockDb, mk) {
					continue
				}
			}
			if filterWindow != nil && !filterWindow(mk) {
				continue
			}
			all = append(all, mk)
		}
		slices.SortStableFunc(all, func(a, b *models.Mock) int {
			if a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
				if a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder {
					return -1
				}
				return 1
			}
			if a.TestModeInfo.ID < b.TestModeInfo.ID {
				return -1
			}
			if a.TestModeInfo.ID > b.TestModeInfo.ID {
				return 1
			}
			return 0
		})
		for _, mk := range all {
			if !visit(mk) {
				return nil
			}
		}
		return nil
	}

	runPass := func(filterPass int) (stopped bool, err error) {
		for k := 0; k < count; k++ {
			e := entryAt(k)
			var mk *models.Mock
			if e.stub == nil {
				decoded, derr := integrations.WindowDecodeOffHeapAt(mockDb, e.globalIdx)
				if derr != nil {
					return false, derr
				}
				if decoded == nil {
					continue
				}
				mk = decoded
			} else {
				cand := *e.stub // fresh shallow copy — zero mutation of cached stub
				postServe, inc := stamp(&cand, e.globalIdx, e.preSetSort, e.origLifetime)
				if !inc {
					continue
				}
				if postServe != nil {
					mk = postServe
				} else {
					mk = &cand
				}
				if !integrations.WindowFilterMock(mockDb, mk) {
					continue
				}
			}
			if filterWindow != nil && !filterWindow(mk) {
				continue
			}
			if filterPass == 1 && mk.TestModeInfo.SortOrder >= 0 {
				continue
			}
			if filterPass == 2 && mk.TestModeInfo.SortOrder < 0 {
				continue
			}
			if !visit(mk) {
				return true, nil
			}
		}
		return false, nil
	}

	if applyMapping {
		_, err := runPass(0)
		return err
	}
	stopped, err := runPass(1)
	if err != nil || stopped {
		return err
	}
	_, err = runPass(2)
	return err
}

func cohortWindowRange(idx *mysqlCohortIndex, winStart, winEnd time.Time) (int, int) {
	if !idx.reqTsMonotonic {
		return 0, len(idx.entries)
	}
	loNano := winStart.Add(-models.MockWindowEdgeSkew).UnixNano()
	hiNano := winEnd.Add(models.MockWindowEdgeSkew).UnixNano()
	lo, _ := slices.BinarySearchFunc(idx.entries, loNano, func(e mysqlCohortEntry, target int64) int {
		if e.reqTsNano < target {
			return -1
		}
		return 1
	})
	hi, _ := slices.BinarySearchFunc(idx.entries, hiNano, func(e mysqlCohortEntry, target int64) int {
		if e.reqTsNano <= target {
			return -1
		}
		return 1
	})
	if hi < lo {
		hi = lo
	}
	return lo, hi
}

func hydrateMySQLCohortStub(mockDb integrations.MockMemDb, stub *models.Mock) (*models.Mock, error) {
	if !isMySQLCohortStub(stub) {
		return stub, nil
	}
	return integrations.WindowDecodeOffHeapAt(mockDb, stub.TestModeInfo.ID)
}
