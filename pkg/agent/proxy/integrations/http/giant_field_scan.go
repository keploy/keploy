package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	httpShapeScanKindGiantFields     = 3
	maxHTTPGiantPreparedFieldItems   = 16384
	maxHTTPGiantPreparedFieldBytes   = 4 << 20
	maxHTTPGiantPreparedFieldBuckets = 64
	httpGiantPreparedBaseEntryBytes  = 64
	httpGiantPreparedStringHdrBytes  = 16
	httpGiantPreparedBitsetWordBytes = 8
)

var (
	errIncompleteHTTPGiantFieldScan = errors.New("incomplete HTTP giant field scan")
	httpGiantFieldJSONParses        atomic.Int64
)

// HTTPGiantFieldJSONParsesForTest returns the cumulative number of JSON body
// decodes performed by giant outside-write field extraction.
func HTTPGiantFieldJSONParsesForTest() int64 {
	return httpGiantFieldJSONParses.Load()
}

// ResetHTTPGiantFieldJSONParsesForTest resets the giant field JSON parse
// counter for tests.
func ResetHTTPGiantFieldJSONParsesForTest() {
	httpGiantFieldJSONParses.Store(0)
}

type httpGiantFieldSpec struct {
	kind   uint8 // 1=path, 2=query, 3=body
	path   string
	sub    string
	segIdx int
}

const (
	httpGiantFieldPath  uint8 = 1
	httpGiantFieldQuery uint8 = 2
	httpGiantFieldBody  uint8 = 3
)

func parseHTTPGiantFieldSpec(fieldPath string) httpGiantFieldSpec {
	switch {
	case strings.HasPrefix(fieldPath, "path."):
		sub := strings.TrimPrefix(fieldPath, "path.")
		idx, err := strconv.Atoi(sub)
		if err != nil || idx < 0 {
			return httpGiantFieldSpec{path: fieldPath}
		}
		return httpGiantFieldSpec{kind: httpGiantFieldPath, path: fieldPath, sub: sub, segIdx: idx}
	case strings.HasPrefix(fieldPath, "query."):
		return httpGiantFieldSpec{kind: httpGiantFieldQuery, path: fieldPath, sub: strings.TrimPrefix(fieldPath, "query.")}
	case strings.HasPrefix(fieldPath, "body."):
		return httpGiantFieldSpec{kind: httpGiantFieldBody, path: fieldPath, sub: strings.TrimPrefix(fieldPath, "body.")}
	default:
		return httpGiantFieldSpec{path: fieldPath}
	}
}

// httpGiantMockFieldReader extracts path/query/body owner fields from a single
// recording while parsing its JSON body, URL query, and URL path at most once
// regardless of how many fields are requested.
type httpGiantMockFieldReader struct {
	m         *models.Mock
	pathDone  bool
	pathSegs  []string
	queryDone bool
	queryVals url.Values
	bodyDone  bool
	bodyOK    bool
	bodyDoc   any
}

func (r *httpGiantMockFieldReader) reset(m *models.Mock) {
	*r = httpGiantMockFieldReader{m: m}
}

func (r *httpGiantMockFieldReader) lookupSpec(spec httpGiantFieldSpec) (string, bool) {
	if r.m == nil || r.m.Spec.HTTPReq == nil || spec.kind == 0 {
		return "", false
	}
	var raw string
	var ok bool
	switch spec.kind {
	case httpGiantFieldPath:
		if !r.pathDone {
			r.pathDone = true
			if rp, okP := recordedURLPath(r.m.Spec.HTTPReq.URL); okP {
				r.pathSegs = strings.Split(strings.Trim(rp, "/"), "/")
			}
		}
		if spec.segIdx >= 0 && spec.segIdx < len(r.pathSegs) {
			raw, ok = r.pathSegs[spec.segIdx], true
		}
	case httpGiantFieldQuery:
		if !r.queryDone {
			r.queryDone = true
			if u, err := url.Parse(r.m.Spec.HTTPReq.URL); err == nil && u != nil {
				r.queryVals = u.Query()
			}
		}
		if r.queryVals != nil {
			if vs, exists := r.queryVals[spec.sub]; exists && len(vs) > 0 {
				raw, ok = strings.Join(vs, ","), true
			}
		}
		if !ok && r.m.Spec.HTTPReq.URLParams != nil {
			if v, exists := r.m.Spec.HTTPReq.URLParams[spec.sub]; exists {
				raw, ok = v, true
			}
		}
	case httpGiantFieldBody:
		if !r.bodyDone {
			r.bodyDone = true
			rb := recordedBody(r.m.Spec.HTTPReq)
			if len(rb) > 0 && pkg.IsJSON(rb) {
				httpGiantFieldJSONParses.Add(1)
				dec := json.NewDecoder(bytes.NewReader(rb))
				dec.UseNumber()
				var doc any
				if dec.Decode(&doc) == nil {
					r.bodyDoc = doc
					r.bodyOK = true
				}
			}
		}
		if r.bodyOK {
			if v, exists := lookupJSONDotPath(r.bodyDoc, spec.sub); exists {
				raw, ok = formatOutsideJSONScalar(v)
			}
		}
	}
	if !ok {
		return "", false
	}
	norm, skip := normalizeOutsideOwnerFieldValue(raw, recordedTimestampOf(r.m))
	if skip {
		return "", false
	}
	return norm, true
}

func (r *httpGiantMockFieldReader) value(fieldPath string) (string, bool) {
	return r.lookupSpec(parseHTTPGiantFieldSpec(fieldPath))
}

type httpGiantPreparedMockFields struct {
	name    string
	vals    []string
	present []uint64
}

func (p httpGiantPreparedMockFields) get(idx int) (string, bool) {
	if idx < 0 || idx >= len(p.vals) {
		return "", false
	}
	word := idx / 64
	bit := uint(idx % 64)
	if word >= len(p.present) || (p.present[word]&(uint64(1)<<bit)) == 0 {
		return "", false
	}
	return p.vals[idx], true
}

type httpGiantPreparedFieldSummary struct {
	byName map[string]httpGiantPreparedMockFields
}

// httpGiantMockFieldLookup serves normalized owner-field values for giant
// outside-write cohorts. On the shared fast path it performs ONE bounded
// integrations.RunSharedPreparedShapeScan per (store, stagingEpoch, pause,
// shape, wantedFieldSet) with UseStructuralOutsideRevision=true so 200
// concurrent or sequential changed writes parse each recording at most once
// total. If a cohort exceeds the 4 MiB / 16,384-item prepared cap, is
// unindexed, or fast paths are bypassed, Lookup falls back transparently to a
// per-recording single-parse reader (at most one JSON parse per recording per
// pass, never one per field).
type httpGiantMockFieldLookup struct {
	specs      []httpGiantFieldSpec
	indexByKey map[string]int
	prepared   map[string]httpGiantPreparedMockFields
	lastMock   *models.Mock
	lastReader httpGiantMockFieldReader
}

func buildHTTPGiantFieldScanKeys(input *req, dynID bool, streamKeys []string) []string {
	if input != nil && input.url != nil && dynID {
		return []string{httpWindowCoarseKey(input.method, input.url.Path)}
	}
	if len(streamKeys) == 0 {
		return nil
	}
	out := make([]string, 0, len(streamKeys))
	seen := make(map[string]struct{}, len(streamKeys))
	for _, k := range streamKeys {
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func newHTTPGiantMockFieldLookup(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	dynID bool,
	streamKeys []string,
	liveFields map[string]string,
) *httpGiantMockFieldLookup {
	if len(liveFields) == 0 {
		return nil
	}
	wanted := make([]string, 0, len(liveFields))
	for fk, lv := range liveFields {
		if fk == "" || lv == "" {
			continue
		}
		wanted = append(wanted, fk)
	}
	if len(wanted) == 0 {
		return nil
	}
	sort.Strings(wanted)
	specs := make([]httpGiantFieldSpec, len(wanted))
	indexByKey := make(map[string]int, len(wanted))
	for i, fk := range wanted {
		specs[i] = parseHTTPGiantFieldSpec(fk)
		indexByKey[fk] = i
	}
	lookup := &httpGiantMockFieldLookup{
		specs:      specs,
		indexByKey: indexByKey,
	}
	if mockDb == nil || input == nil || input.url == nil || httpCompareBypassFastPaths.Load() {
		return lookup
	}
	scanKeys := buildHTTPGiantFieldScanKeys(input, dynID, streamKeys)
	if len(scanKeys) == 0 {
		return lookup
	}
	shapeParts := make([]string, 0, 2+len(wanted))
	shapeParts = append(shapeParts, httpOutsideWriteShapeKey(input, live, dynID), strings.Join(scanKeys, "\x01"))
	shapeParts = append(shapeParts, wanted...)
	key := integrations.ShapeScanKey{
		Kind:    models.HTTP,
		SubKind: httpShapeScanKindGiantFields,
		Shape:   strings.Join(shapeParts, "\x00"),
	}
	limits := integrations.ShapeScanLimits{
		MaxItems:                     maxHTTPGiantPreparedFieldItems,
		MaxBytes:                     maxHTTPGiantPreparedFieldBytes,
		MaxBuckets:                   maxHTTPGiantPreparedFieldBuckets,
		UseStructuralOutsideRevision: true,
	}
	words := (len(specs) + 63) / 64
	res, _, err := integrations.RunSharedPreparedShapeScan[httpGiantPreparedMockFields, httpGiantPreparedFieldSummary](
		ctx,
		mockDb,
		key,
		limits,
		func(_ context.Context, visit func(name string, load func() (*models.Mock, error)) bool) error {
			used, rErr := integrations.RangeAllRecordedSetByKeys(mockDb, models.HTTP, scanKeys, visit)
			if rErr != nil {
				return rErr
			}
			if !used {
				used, rErr = integrations.RangeRecordedSetByKeys(mockDb, models.HTTP, scanKeys, visit)
				if rErr != nil {
					return rErr
				}
			}
			if !used {
				return errIncompleteHTTPGiantFieldScan
			}
			return nil
		},
		func(m *models.Mock) (httpGiantPreparedMockFields, int64, bool) {
			if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || m.Name == "" {
				return httpGiantPreparedMockFields{}, 0, false
			}
			var r httpGiantMockFieldReader
			r.reset(m)
			vals := make([]string, len(specs))
			present := make([]uint64, words)
			approx := int64(httpGiantPreparedBaseEntryBytes + len(m.Name) +
				len(vals)*httpGiantPreparedStringHdrBytes +
				len(present)*httpGiantPreparedBitsetWordBytes)
			for i, sp := range specs {
				if v, ok := r.lookupSpec(sp); ok {
					vals[i] = v
					present[i/64] |= uint64(1) << uint(i%64)
					approx += int64(len(v))
				}
			}
			return httpGiantPreparedMockFields{
				name:    m.Name,
				vals:    vals,
				present: present,
			}, approx, true
		},
		func(sum *httpGiantPreparedFieldSummary, item httpGiantPreparedMockFields, _ int64) {
			if sum.byName == nil {
				sum.byName = make(map[string]httpGiantPreparedMockFields, 64)
			}
			sum.byName[item.name] = item
		},
	)
	if err == nil && len(res.Summary.byName) > 0 {
		lookup.prepared = res.Summary.byName
	}
	return lookup
}

// Value returns the normalized owner-field value for (m, fieldPath). When m is
// present in the shared prepared field index, no JSON/URL parse occurs;
// otherwise m is parsed at most once across consecutive field lookups on m.
func (l *httpGiantMockFieldLookup) Value(m *models.Mock, fieldPath string) (string, bool) {
	if l == nil || m == nil || m.Spec.HTTPReq == nil {
		return "", false
	}
	idx, known := l.indexByKey[fieldPath]
	if known && l.prepared != nil && m.Name != "" {
		if entry, ok := l.prepared[m.Name]; ok {
			return entry.get(idx)
		}
	}
	if l.lastMock != m {
		l.lastMock = m
		l.lastReader.reset(m)
	}
	if known {
		return l.lastReader.lookupSpec(l.specs[idx])
	}
	return l.lastReader.value(fieldPath)
}
